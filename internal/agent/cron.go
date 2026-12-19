package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/pkg/types"
)

// cronJournalRetention bounds how long a journal entry the cluster never
// resolved is kept.
const cronJournalRetention = 7 * 24 * time.Hour

// cronRunner runs one firing's container to completion (nerdctl.RunCronJob
// in production).
type cronRunner func(ctx context.Context, firingID, image string, command, env, networks []string,
	insecureRegistry bool, registryCABundle string, timeout time.Duration) (exitCode int32, outputTail string, durationMS int64, timedOut bool, err error)

// cronRun is a firing executing on this agent. done is closed once resp is set.
type cronRun struct {
	done chan struct{}
	resp *gen.ExecuteCronFiringResponse
}

// cronJournalEntry is <data-dir>/cron/<firing-id>.json. It is written with
// State "started" before the container starts and rewritten as "finished"
// with the result, so a later leader can tell "never started" (no entry)
// from "started, outcome lost" (started, with no run attached) and recover a
// finished result without rerunning the job.
type cronJournalEntry struct {
	FiringID   string                         `json:"firing_id"`
	JobID      string                         `json:"job_id"`
	State      string                         `json:"state"` // "started" | "finished"
	StartedAt  time.Time                      `json:"started_at"`
	FinishedAt time.Time                      `json:"finished_at,omitzero"`
	Result     *gen.ExecuteCronFiringResponse `json:"result,omitempty"`
}

const (
	journalStarted  = "started"
	journalFinished = "finished"
)

// ExecuteCronFiring runs one cron job firing to completion and blocks until
// it finishes or times out. The run is owned by the agent, not by the RPC:
// it is bound to the job timeout, so a leader that dies mid-call does not
// kill the nerdctl client and orphan the container. A firing ID this agent
// already knows is never started twice — the call attaches to the run in
// progress or returns the journaled result.
func (a *Agent) ExecuteCronFiring(ctx context.Context, req *gen.ExecuteCronFiringRequest) (*gen.ExecuteCronFiringResponse, error) {
	if req.FiringId == "" {
		return nil, status.Error(codes.InvalidArgument, "firing_id is required")
	}
	if req.Image == "" {
		return nil, status.Error(codes.InvalidArgument, "image is required")
	}
	run, resp, err := a.startCronRun(req)
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	select {
	case <-run.done:
		return run.resp, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// startCronRun returns the run to wait on, or a response that settles the
// call without one (a journaled result or a refusal to start).
func (a *Agent) startCronRun(req *gen.ExecuteCronFiringRequest) (*cronRun, *gen.ExecuteCronFiringResponse, error) {
	a.cronMu.Lock()
	defer a.cronMu.Unlock()
	if run := a.cronRuns[req.FiringId]; run != nil {
		return run, nil, nil
	}
	entry, err := a.readCronJournal(req.FiringId)
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "read cron journal: %v", err)
	}
	switch {
	case entry != nil && entry.State == journalFinished && entry.Result != nil:
		return nil, entry.Result, nil
	case entry != nil:
		// Started under an earlier agent process; its outcome was lost.
		return nil, nil, status.Error(codes.Aborted, "firing was started but the agent restarted before it finished; outcome unknown")
	}
	if a.peer != nil {
		if fr, ok := a.peer.State().CronFirings[req.FiringId]; ok && cronTerminal(fr.Status) {
			// A deposed leader dispatching a firing the cluster already resolved.
			return nil, &gen.ExecuteCronFiringResponse{Accepted: false, Reason: "firing already resolved as " + fr.Status.String() + "; not starting it"}, nil
		}
	}
	if a.runCron == nil {
		return nil, nil, status.Error(codes.FailedPrecondition, "this agent cannot run cron jobs")
	}
	now := time.Now()
	if err := a.writeCronJournal(cronJournalEntry{FiringID: req.FiringId, JobID: req.JobId, State: journalStarted, StartedAt: now}); err != nil {
		// Nothing started: a definite outcome.
		return nil, &gen.ExecuteCronFiringResponse{Accepted: false, Reason: "write cron journal: " + err.Error()}, nil
	}

	run := &cronRun{done: make(chan struct{})}
	if a.cronRuns == nil {
		a.cronRuns = make(map[string]*cronRun)
	}
	a.cronRuns[req.FiringId] = run
	go a.executeCronRun(req, run, now)
	return run, nil, nil
}

func (a *Agent) executeCronRun(req *gen.ExecuteCronFiringRequest, run *cronRun, startedAt time.Time) {
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 5 * time.Minute // defensive fallback; the leader always sets this from job.Timeout, which CreateCronJob validates as >0
	}
	var registryCABundle string
	if a.peer != nil {
		registryCABundle = types.RegistryTrustBundle(a.peer.State().TrustedCAs)
	}

	exitCode, outputTail, durationMS, timedOut, err := a.runCron(
		nerdctl.WithRegistryLogins(context.Background(), types.RegistryLoginsFromProto(req.RegistryLogins)), req.FiringId, req.Image, req.Command, req.Env, req.Networks,
		req.InsecureRegistry, registryCABundle, timeout,
	)
	resp := &gen.ExecuteCronFiringResponse{
		Accepted:   true,
		ExitCode:   exitCode,
		TimedOut:   timedOut,
		DurationMs: durationMS,
		OutputTail: outputTail,
	}
	if err != nil {
		resp = &gen.ExecuteCronFiringResponse{Accepted: false, Reason: err.Error()}
	}
	if jerr := a.writeCronJournal(cronJournalEntry{FiringID: req.FiringId, JobID: req.JobId, State: journalFinished,
		StartedAt: startedAt, FinishedAt: time.Now(), Result: resp}); jerr != nil {
		slog.Error("cron: journal result failed; a later leader will see the outcome as unknown",
			"firing", req.FiringId, "err", jerr)
	}

	a.cronMu.Lock()
	run.resp = resp
	close(run.done)
	delete(a.cronRuns, req.FiringId)
	a.cronMu.Unlock()
}

// GetCronFiring reports what this agent knows about a firing.
func (a *Agent) GetCronFiring(_ context.Context, req *gen.GetCronFiringRequest) (*gen.GetCronFiringResponse, error) {
	if req.FiringId == "" {
		return nil, status.Error(codes.InvalidArgument, "firing_id is required")
	}
	a.cronMu.Lock()
	defer a.cronMu.Unlock()
	if a.cronRuns[req.FiringId] != nil {
		return &gen.GetCronFiringResponse{State: gen.CronFiringRunState_CRON_RUN_RUNNING}, nil
	}
	entry, err := a.readCronJournal(req.FiringId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read cron journal: %v", err)
	}
	switch {
	case entry == nil:
		return &gen.GetCronFiringResponse{State: gen.CronFiringRunState_CRON_RUN_UNKNOWN}, nil
	case entry.State == journalFinished && entry.Result != nil:
		return &gen.GetCronFiringResponse{State: gen.CronFiringRunState_CRON_RUN_FINISHED, Result: entry.Result}, nil
	default:
		return &gen.GetCronFiringResponse{State: gen.CronFiringRunState_CRON_RUN_INTERRUPTED}, nil
	}
}

// pruneCronJournal deletes entries the cluster has resolved (terminal in, or
// pruned from, the local Raft state) and any older than the retention
// window. Entries for runs still in progress are kept.
func (a *Agent) pruneCronJournal() {
	if a.cronDir == "" {
		return
	}
	files, err := os.ReadDir(a.cronDir)
	if err != nil {
		return
	}
	var firings map[string]types.CronFiring
	if a.peer != nil {
		firings = a.peer.State().CronFirings
	}
	a.cronMu.Lock()
	defer a.cronMu.Unlock()
	for _, f := range files {
		id, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok || a.cronRuns[id] != nil {
			continue
		}
		info, err := f.Info()
		if err != nil {
			continue
		}
		resolved := false
		if a.peer != nil {
			fr, known := firings[id]
			resolved = !known || cronTerminal(fr.Status)
		}
		if resolved || time.Since(info.ModTime()) > cronJournalRetention {
			_ = os.Remove(filepath.Join(a.cronDir, f.Name()))
		}
	}
}

func cronTerminal(s types.FiringStatus) bool {
	return s == types.FiringSucceeded || s == types.FiringFailed || s == types.FiringLost
}

func (a *Agent) cronJournalPath(firingID string) (string, error) {
	if a.cronDir == "" {
		return "", errors.New("no cron journal directory")
	}
	if firingID == "" || strings.ContainsAny(firingID, `/\`) || firingID == "." || firingID == ".." {
		return "", fmt.Errorf("invalid firing id %q", firingID)
	}
	return filepath.Join(a.cronDir, firingID+".json"), nil
}

// readCronJournal returns nil, nil when there is no entry.
func (a *Agent) readCronJournal(firingID string) (*cronJournalEntry, error) {
	path, err := a.cronJournalPath(firingID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var e cronJournalEntry
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &e, nil
}

// writeCronJournal durably replaces the entry: write a temp file, fsync it,
// rename it into place, then fsync the directory.
func (a *Agent) writeCronJournal(e cronJournalEntry) error {
	path, err := a.cronJournalPath(e.FiringID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.cronDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(a.cronDir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(a.cronDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
