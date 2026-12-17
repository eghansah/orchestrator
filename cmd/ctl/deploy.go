package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/appfile"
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
	return &gen.DeployRequest{Manifest: &gen.AppManifest{
		Name: m.Name, Image: m.Image, Port: m.Port, Replicas: uint32(m.Replicas), Env: m.Env,
	}}, notices, nil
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
		return exitFailed, fmt.Sprintf("release %d of %s failed: %s", r.Number, app, r.Error)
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
	r, err := client.Deploy(c, req)
	if err != nil {
		die("deploy: %v", err)
	}
	app := req.Manifest.Name
	if *detach {
		report(r, "release %d of %s recorded; follow it with: ctl app releases %s\n", r.Number, app, app)
		return
	}
	if !jsonOutput {
		fmt.Printf("deploying release %d of %s (%s)\nCtrl-C stops following; the deploy continues\n", r.Number, app, r.Image)
	}
	wctx, stop := context.WithTimeout(context.Background(), *timeout)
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
