package control

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	// cronTickInterval is well under the 60s granularity of standard 5-field
	// cron expressions, so no minute boundary is ever skipped between ticks.
	cronTickInterval = 5 * time.Second
	// cronRPCDeadlineSlack is added to a job's own Timeout for the leader's
	// RPC context, so the RPC deadline never expires before the agent's own
	// timeout has had a chance to fire and return a clean result.
	cronRPCDeadlineSlack = 10 * time.Second
	// maxCronAutoRetries caps automatic retries of a Lost firing for the
	// same (job, scheduled_at) under at-least-once delivery.
	maxCronAutoRetries = 3
	// cronRecoveryGrace is how long a claim must be old before a node's
	// "never started" answer is acted on, so a deposed leader's dispatch
	// still in flight is not overtaken. It also pads the unreachable-node
	// deadline beyond the job timeout and RPC slack.
	cronRecoveryGrace = 30 * time.Second
	// cronQueryTimeout bounds one GetCronFiring call.
	cronQueryTimeout = 5 * time.Second
)

// CronScheduler claims and executes due cron jobs. It only acts when running
// on the leader node, mirroring Reconciler's shape — but unlike Reconciler
// it doesn't hold a direct *agent.Agent reference, since firing execution
// dials the target node's NodeService directly (via ctrl.dialNode), the same
// way Reconciler.tryPlace does through ctrl.placeOnNode.
type CronScheduler struct {
	ctrl *Server

	// lastTick and wasLeader are only ever touched from the single Run
	// goroutine's sequential tick() calls, so they need no lock.
	lastTick  time.Time
	wasLeader bool

	// executing holds the firings this process is executing or attached
	// to; recovery leaves those alone.
	execMu    sync.Mutex
	executing map[string]bool
}

func NewCronScheduler(ctrl *Server) *CronScheduler {
	return &CronScheduler{ctrl: ctrl}
}

func (cs *CronScheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(cronTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cs.tick(ctx)
		}
	}
}

func (cs *CronScheduler) tick(ctx context.Context) {
	if !cs.ctrl.peer.IsLeader() {
		cs.wasLeader = false
		return
	}

	now := time.Now()

	// First tick after becoming leader: establish a forward-only baseline
	// and do nothing else this tick. This is what makes "no catch-up
	// window" correct automatically — a newly-elected leader looks forward
	// from the moment it took over, rather than replaying a job's entire
	// cron history against a zero-value or stale lastTick.
	if !cs.wasLeader {
		cs.wasLeader = true
		cs.lastTick = now
		cs.recoverFirings(cs.ctrl.peer.State())
		return
	}

	state := cs.ctrl.peer.State()
	cs.recoverFirings(state)

	for _, job := range state.CronJobs {
		if job.Paused {
			continue
		}
		sched, err := cron.ParseStandard(job.Schedule)
		if err != nil {
			slog.Warn("cron: invalid schedule, skipping", "job", job.Name, "schedule", job.Schedule, "err", err)
			continue
		}
		dueTime := sched.Next(cs.lastTick)
		if dueTime.After(now) {
			continue // not due in the (lastTick, now] window evaluated this tick
		}
		cs.tryClaimAndExecute(ctx, job, dueTime, state)
	}

	cs.retrySweep(ctx, state)

	cs.lastTick = now
}

// tryClaimAndExecute applies the MVP concurrency policy (skip if a live
// firing already exists — the design doc's default "Forbid" behavior
// without the full policy enum), then claims and spawns execution.
func (cs *CronScheduler) tryClaimAndExecute(ctx context.Context, job types.CronJobSpec, scheduledAt time.Time, state internraft.ClusterState) {
	if cs.hasLiveFiring(job.ID, state) {
		return
	}
	cs.claimAndExecute(ctx, job, scheduledAt)
}

// hasLiveFiring reports whether job already has a Claimed or Running firing.
func (cs *CronScheduler) hasLiveFiring(jobID string, state internraft.ClusterState) bool {
	for _, fr := range state.CronFirings {
		if fr.JobID != jobID {
			continue
		}
		if fr.Status == types.FiringClaimed || fr.Status == types.FiringRunning {
			return true
		}
	}
	return false
}

// retrySweep runs every tick, after the due-scan: for each AtLeastOnce job,
// if its most-recently-scheduled firing is Lost and under the retry cap,
// claim a fresh attempt for the same (job, scheduled_at). Failed firings are
// never auto-retried — a nonzero exit code is a definite application
// outcome, not an infrastructure ambiguity, and retrying it would blur
// delivery semantics with masking application bugs.
func (cs *CronScheduler) retrySweep(ctx context.Context, state internraft.ClusterState) {
	for _, job := range state.CronJobs {
		if job.Paused || job.DeliveryTag != types.AtLeastOnce {
			continue
		}
		latest, ok := latestFiring(job.ID, state)
		if !ok || latest.Status != types.FiringLost {
			continue
		}
		if latest.Attempt >= maxCronAutoRetries {
			continue
		}
		if cs.hasLiveFiring(job.ID, state) {
			continue
		}
		cs.claimAndExecute(ctx, job, latest.ScheduledAt)
	}
}

// latestFiring returns jobID's last firing in (ScheduledAt, Attempt, ID)
// order — the FSM's history-pruning order. Retries share ScheduledAt, so
// ordering by it alone could pick attempt 1 and let attempts pass the cap.
func latestFiring(jobID string, state internraft.ClusterState) (types.CronFiring, bool) {
	var latest types.CronFiring
	found := false
	for _, fr := range state.CronFirings {
		if fr.JobID != jobID {
			continue
		}
		if !found || firingAfter(fr, latest) {
			latest = fr
			found = true
		}
	}
	return latest, found
}

func firingAfter(a, b types.CronFiring) bool {
	if !a.ScheduledAt.Equal(b.ScheduledAt) {
		return a.ScheduledAt.After(b.ScheduledAt)
	}
	if a.Attempt != b.Attempt {
		return a.Attempt > b.Attempt
	}
	return a.ID > b.ID
}

// claimAndExecute picks a healthy node, commits a ClaimCronFiring, and — on
// success — spawns executeFiring in its own goroutine so concurrently-due
// jobs run in parallel rather than blocking the tick loop or each other.
// Returns the claimed firing's ID so RunCronJobNow can hand it straight back
// to the caller; the regular due-scan/retry-sweep callers ignore it.
func (cs *CronScheduler) claimAndExecute(ctx context.Context, job types.CronJobSpec, scheduledAt time.Time) (firingID string, err error) {
	nodeID, addr, certDER, err := cs.ctrl.pickNode()
	if err != nil {
		slog.Warn("cron: no healthy node for due job", "job", job.Name, "err", err)
		return "", err
	}

	firing := types.CronFiring{
		ID:          newID(),
		JobID:       job.ID,
		NodeID:      nodeID,
		ScheduledAt: scheduledAt,
		Status:      types.FiringClaimed,
		ClaimedAt:   time.Now(),
	}
	if err := cs.ctrl.peer.ClaimCronFiring(firing); err != nil {
		// Uniqueness rejection (another leader/tick already claimed this
		// key) or a since-lost-leadership race — not fatal, just skip.
		slog.Debug("cron: claim firing rejected", "job", job.Name, "err", err)
		return "", err
	}

	cs.setExecuting(firing.ID, true)
	go cs.executeFiring(firing, job, addr, certDER)
	return firing.ID, nil
}

func (cs *CronScheduler) setExecuting(firingID string, on bool) {
	cs.execMu.Lock()
	defer cs.execMu.Unlock()
	if cs.executing == nil {
		cs.executing = make(map[string]bool)
	}
	if on {
		cs.executing[firingID] = true
	} else {
		delete(cs.executing, firingID)
	}
}

func (cs *CronScheduler) isExecuting(firingID string) bool {
	cs.execMu.Lock()
	defer cs.execMu.Unlock()
	return cs.executing[firingID]
}

// recoverFirings resolves Claimed/Running firings this process is not
// executing — typically ones a previous leader claimed — by asking the
// assigned node's journal, so none is stranded (blocking its job forever)
// or run twice:
//
//   - finished: commit the journaled result (no rerun).
//   - running: attach (ExecuteCronFiring on a known firing ID waits for it).
//   - never started (once the claim is cronRecoveryGrace old):
//     at-least-once → Lost, so the retry sweep claims a new attempt;
//     at-most-once → Failed "not started".
//   - interrupted (started, outcome lost), or node unreachable past
//     timeout+slack+grace: at-least-once → Lost; at-most-once → Failed.
func (cs *CronScheduler) recoverFirings(state internraft.ClusterState) {
	for _, fr := range state.CronFirings {
		if (fr.Status != types.FiringClaimed && fr.Status != types.FiringRunning) || cs.isExecuting(fr.ID) {
			continue
		}
		job, jobOK := state.CronJobs[fr.JobID]
		n, nodeOK := state.Nodes[fr.NodeID]
		var res *gen.GetCronFiringResponse
		qerr := errors.New("node left the cluster")
		if nodeOK {
			res, qerr = cs.queryFiring(n, fr.ID)
		}
		if qerr != nil {
			since := fr.ClaimedAt
			if !fr.StartedAt.IsZero() {
				since = fr.StartedAt
			}
			if time.Since(since) > job.Timeout+cronRPCDeadlineSlack+cronRecoveryGrace {
				cs.resolveAmbiguous(fr, job, "outcome unknown: node unreachable: "+qerr.Error())
			}
			continue
		}
		switch res.State {
		case gen.CronFiringRunState_CRON_RUN_FINISHED:
			slog.Info("cron: recovered finished firing from its node", "firing", fr.ID, "job", fr.JobID)
			cs.commitResponse(fr, res.Result)
		case gen.CronFiringRunState_CRON_RUN_RUNNING:
			if jobOK {
				slog.Info("cron: re-attaching to running firing", "firing", fr.ID, "job", fr.JobID)
				cs.setExecuting(fr.ID, true)
				go cs.executeFiring(fr, job, n.Address, n.TLSCert)
			}
		case gen.CronFiringRunState_CRON_RUN_INTERRUPTED:
			cs.resolveAmbiguous(fr, job, "outcome unknown: the node's agent restarted during the run")
		default: // CRON_RUN_UNKNOWN: the journal is written before start, so it never started
			if time.Since(fr.ClaimedAt) > cronRecoveryGrace {
				if job.DeliveryTag == types.AtLeastOnce {
					cs.commitResult(fr, types.FiringLost, 0, 0, "", "not started on its node (leader changed before dispatch)")
				} else {
					cs.commitResult(fr, types.FiringFailed, 0, 0, "", "not started (leader changed before dispatch)")
				}
			}
		}
	}
}

// resolveAmbiguous settles a firing whose outcome cannot be known.
func (cs *CronScheduler) resolveAmbiguous(fr types.CronFiring, job types.CronJobSpec, reason string) {
	status := types.FiringFailed
	if job.DeliveryTag == types.AtLeastOnce {
		status = types.FiringLost
	}
	cs.commitResult(fr, status, 0, 0, "", reason)
}

func (cs *CronScheduler) queryFiring(n types.Node, firingID string) (*gen.GetCronFiringResponse, error) {
	conn, err := cs.ctrl.dialNode(n.Address, n.TLSCert)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), cronQueryTimeout)
	defer cancel()
	return gen.NewNodeServiceClient(conn).GetCronFiring(ctx, &gen.GetCronFiringRequest{FiringId: firingID})
}

// executeFiring dials the claimed node and runs the firing to completion via
// the synchronous ExecuteCronFiring RPC, then commits the result via Raft.
// The RPC context is deliberately rooted at context.Background(), not the
// tick's ctx, since a firing can run for up to job.Timeout+cronRPCDeadlineSlack
// — far longer than a single 5s tick.
//
// A result that fails to commit (e.g. leadership was lost) is not retried
// here: the firing stays live in Raft and the next leader's recoverFirings
// reads the result back from the node's journal.
func (cs *CronScheduler) executeFiring(firing types.CronFiring, job types.CronJobSpec, addr string, certDER []byte) {
	defer cs.setExecuting(firing.ID, false)
	if firing.Status == types.FiringClaimed {
		_ = cs.ctrl.peer.MarkCronFiringRunning(firing.ID, time.Now()) // best-effort; UI just shows Claimed a bit longer if this fails
	}

	conn, err := cs.ctrl.dialNode(addr, certDER)
	if err != nil {
		cs.commitResult(firing, types.FiringLost, 0, 0, "", "dial node: "+err.Error())
		return
	}
	defer conn.Close()

	rpcCtx, cancel := context.WithTimeout(context.Background(), job.Timeout+cronRPCDeadlineSlack)
	defer cancel()

	resp, err := gen.NewNodeServiceClient(conn).ExecuteCronFiring(rpcCtx, &gen.ExecuteCronFiringRequest{
		FiringId:         firing.ID,
		JobId:            job.ID,
		Image:            job.Image,
		Command:          job.Command,
		Env:              job.Env,
		Networks:         job.Networks,
		InsecureRegistry: job.InsecureRegistry,
		TimeoutSeconds:   int64(job.Timeout.Seconds()),
		RegistryLogins:   types.RegistryLoginsToProto(cs.ctrl.RegistryLogins(rpcCtx, []string{job.Image})),
	})
	if err != nil {
		// The RPC's own failure (dial dropped mid-call, deadline exceeded,
		// node process gone) is the down-detection signal — no separate
		// node-liveness polling needed.
		finalStatus := types.FiringLost
		if job.DeliveryTag == types.AtMostOnce {
			finalStatus = types.FiringFailed // never auto-retried under at-most-once
		}
		cs.commitResult(firing, finalStatus, 0, 0, "", "execute rpc: "+err.Error())
		return
	}
	cs.commitResponse(firing, resp)
}

// commitResponse commits the outcome an agent reported for firing.
func (cs *CronScheduler) commitResponse(firing types.CronFiring, resp *gen.ExecuteCronFiringResponse) {
	if !resp.Accepted {
		// The agent knows for certain it didn't run (bad request, pull
		// failure) — a definite outcome, not an ambiguous one.
		cs.commitResult(firing, types.FiringFailed, 0, 0, "", resp.Reason)
		return
	}

	final := types.FiringSucceeded
	errMsg := ""
	switch {
	case resp.TimedOut:
		final, errMsg = types.FiringFailed, "execution timed out"
	case resp.ExitCode != 0:
		final = types.FiringFailed
	}
	cs.commitResult(firing, final, resp.ExitCode, resp.DurationMs, resp.OutputTail, errMsg)
}

func (cs *CronScheduler) commitResult(firing types.CronFiring, status types.FiringStatus, exitCode int32, durationMS int64, outputTail, errMsg string) {
	result := types.CronFiring{
		ID:         firing.ID,
		Status:     status,
		ExitCode:   exitCode,
		DurationMS: durationMS,
		OutputTail: outputTail,
		Error:      errMsg,
		FinishedAt: time.Now(),
	}
	if err := cs.ctrl.peer.ApplyCronFiringResult(result); err != nil {
		if internraft.IsRejected(err) {
			// Already resolved (e.g. by recovery); the FSM keeps the first result.
			slog.Info("cron: firing result not applied", "firing", firing.ID, "job", firing.JobID, "err", err)
			return
		}
		slog.Error("cron: commit firing result failed", "firing", firing.ID, "job", firing.JobID, "err", err)
	}
}
