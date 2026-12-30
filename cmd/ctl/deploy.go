package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/appfile"
	"github.com/eghansah/orchestrator/pkg/types"
)

// The cluster gives a release five minutes; wait a little longer for its answer.
const defaultDeployWait = 6 * time.Minute

var defaultAppFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// deployRequest builds the request for the app described in a Compose file.
func deployRequest(data []byte) (*gen.DeployRequest, []string, error) {
	m, notices, err := appfile.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	manifest := &gen.AppManifest{
		Name: m.Name, Image: m.Image, Port: m.Port, Replicas: uint32(m.Replicas), Env: m.Env, Health: m.Health, Domain: m.Domain,
		CpuMillis: m.CPUMillis, MemoryBytes: m.MemoryBytes,
	}
	for _, sec := range m.Secrets {
		out := &gen.AppSecret{Name: sec.Name, Target: sec.Target, Env: sec.Env}
		if sec.EffectiveScope() == types.SecretScopeGlobal {
			out.Global = sec.GlobalName()
		}
		manifest.Secrets = append(manifest.Secrets, out)
	}
	return &gen.DeployRequest{Manifest: manifest}, notices, nil
}

// requireAppSecretSupport refuses to send secrets to a cluster with an older
// node: an older leader would drop the field and deploy the app without them.
func requireAppSecretSupport(ctx context.Context, client gen.ControlServiceClient, m *gen.AppManifest) error {
	if len(m.Secrets) == 0 {
		return nil
	}
	resp, err := client.ListNodes(ctx, &gen.ListNodesRequest{})
	if err != nil {
		return err
	}
	required, what := raft.AppSecretsProtocol, "app secrets"
	if slices.ContainsFunc(m.Secrets, func(s *gen.AppSecret) bool { return s.Env != "" }) {
		required, what = raft.EnvSecretsProtocol, "secrets as environment variables"
	}
	for _, n := range resp.Nodes {
		if n.ProtocolVersion < required {
			return fmt.Errorf("%s need every node upgraded first; node %s is older", what, n.NodeId)
		}
	}
	return nil
}

func readAppFile(path string) ([]byte, error) {
	if path != "" {
		return os.ReadFile(path)
	}
	for _, name := range defaultAppFiles {
		data, err := os.ReadFile(name)
		if !errors.Is(err, fs.ErrNotExist) {
			return data, err
		}
	}
	return nil, errors.New("no compose.yaml here; name one with -f")
}

// waitForRelease polls until the release has finished. A missing answer (for
// example during a leader election) is tried again until ctx ends.
func waitForRelease(ctx context.Context, client gen.ControlServiceClient, app string, number uint32, poll time.Duration) (*gen.Release, error) {
	var last *gen.Release
	for {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		r, err := client.GetRelease(rctx, &gen.GetReleaseRequest{App: app, Number: number})
		cancel()
		switch {
		case err == nil:
			last = r
			if r.Status != "pending" && r.Status != "deploying" {
				return r, nil
			}
		case exitCodeFor(err) != exitRetryable:
			return last, err
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// releaseOutcome is the exit code and message for a finished release.
func releaseOutcome(app string, r *gen.Release) (int, string) {
	switch r.Status {
	case "live":
		return 0, fmt.Sprintf("release %d of %s is live", r.Number, app)
	case "failed":
		message := fmt.Sprintf("release %d of %s failed: %s", r.Number, app, r.Error)
		if r.WillRollBack {
			message += fmt.Sprintf("; the last live release is being restored (ctl app releases %s)", app)
		}
		return exitFailed, message
	case "cancelled":
		return exitRejected, fmt.Sprintf("release %d of %s was cancelled", r.Number, app)
	}
	return exitWaiting, fmt.Sprintf("release %d of %s is still %s", r.Number, app, r.Status)
}

func deployCmd(server string, args []string) {
	flags := flag.NewFlagSet("deploy", flag.ExitOnError)
	file := flags.String("f", "", "Compose file (default compose.yaml)")
	detach := flags.Bool("detach", false, "return once the release is recorded")
	timeout := flags.Duration("timeout", defaultDeployWait, "how long to follow the release")
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl deploy [-f FILE] [--detach] [--timeout D]")
		flags.PrintDefaults()
	}
	_ = flags.Parse(args)
	if flags.NArg() != 0 {
		flags.Usage()
		os.Exit(exitUsage)
	}
	data, err := readAppFile(*file)
	if err != nil {
		fail(exitUsage, "%v", err)
	}
	req, notices, err := deployRequest(data)
	if err != nil {
		fail(exitUsage, "%v", err)
	}
	for _, n := range notices {
		fmt.Fprintln(os.Stderr, "note:", n)
	}

	conn, client := dial(server)
	defer conn.Close()
	// Looking up the image's digest can be slow.
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := requireAppSecretSupport(c, client, req.Manifest); err != nil {
		die("deploy: %v", err)
	}
	r, err := client.Deploy(c, req)
	if err != nil {
		die("deploy: %v", err)
	}
	followRelease(client, req.Manifest.Name, r, *detach, *timeout)
}

// followRelease reports on a release just recorded until it finishes, unless
// detach is set, and exits with its outcome.
func followRelease(client gen.ControlServiceClient, app string, r *gen.Release, detach bool, timeout time.Duration) {
	if detach {
		report(r, "release %d of %s recorded; follow it with: ctl app releases %s\n", r.Number, app, app)
		return
	}
	if !jsonOutput {
		what := "deploying"
		if r.RollbackOf != 0 {
			what = fmt.Sprintf("restoring release %d as", r.RollbackOf)
		}
		fmt.Printf("%s release %d of %s (%s)\nCtrl-C stops following; the deploy continues\n", what, r.Number, app, r.Image)
		if r.RollbackOf != 0 && len(r.Secrets) > 0 {
			fmt.Println("note: secret values are not rolled back; the app gets the current ones")
		}
	}
	wctx, stop := context.WithTimeout(context.Background(), timeout)
	defer stop()
	last, err := waitForRelease(wctx, client, app, r.Number, waitPoll)
	if last == nil {
		last = r
	}
	code, message := releaseOutcome(app, last)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		code, message = exitCodeFor(err), fmt.Sprintf("follow release %d of %s: %v", r.Number, app, err)
	}
	if code != 0 {
		fail(code, "%s", message)
	}
	report(last, "%s\n", message)
}

func rollbackCmd(server string, args []string) {
	flags := flag.NewFlagSet("rollback", flag.ExitOnError)
	to := flags.Uint("to", 0, "release to restore (default: the previous good one)")
	detach := flags.Bool("detach", false, "return once the release is recorded")
	timeout := flags.Duration("timeout", defaultDeployWait, "how long to follow the release")
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl rollback NAME [--to N] [--detach] [--timeout D]")
		flags.PrintDefaults()
	}
	// The name may come before the flags.
	app := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		app, args = args[0], args[1:]
	}
	_ = flags.Parse(args)
	if app == "" && flags.NArg() == 1 {
		app = flags.Arg(0)
	} else if flags.NArg() != 0 {
		app = ""
	}
	if app == "" {
		flags.Usage()
		os.Exit(exitUsage)
	}
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	r, err := client.Rollback(c, &gen.RollbackRequest{App: app, Number: uint32(*to)})
	if err != nil {
		die("rollback: %v", err)
	}
	followRelease(client, app, r, *detach, *timeout)
}
