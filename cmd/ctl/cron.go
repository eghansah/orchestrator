package main

import (
	"cmp"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func cronCmd(server string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl cron <create|list|delete|pause|resume|run-now|status> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		cronCreateCmd(server, rest)
	case "list":
		cronListCmd(server, rest)
	case "delete":
		cronDeleteCmd(server, rest)
	case "pause":
		cronPauseCmd(server, rest)
	case "resume":
		cronResumeCmd(server, rest)
	case "run-now":
		cronRunNowCmd(server, rest)
	case "status":
		cronStatusCmd(server, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl cron: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func cronCreateCmd(server string, args []string) {
	fs := flag.NewFlagSet("cron create", flag.ExitOnError)
	name := fs.String("name", "", "unique cron job name (required)")
	schedule := fs.String("schedule", "", "standard 5-field cron expression, e.g. \"0 3 * * *\" (required)")
	timeout := fs.String("timeout", "5m", "hard execution timeout, e.g. \"30s\", \"5m\"")
	delivery := fs.String("delivery", "at-least-once", "delivery semantics: at-least-once or at-most-once")
	insecureRegistry := fs.Bool("insecure-registry", false, "allow pulling from a plain-HTTP or self-signed registry")
	var envs, networks stringList
	fs.Var(&envs, "e", "environment variable `KEY=VALUE` (repeatable)")
	fs.Var(&networks, "network", "extra nerdctl network to attach (repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl cron create --name NAME --schedule \"CRON\" [flags] IMAGE [COMMAND...]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if *name == "" {
		fmt.Fprintln(os.Stderr, "error: --name is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	if *schedule == "" {
		fmt.Fprintln(os.Stderr, "error: --schedule is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "error: IMAGE is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	image := fs.Arg(0)

	// Go's flag package stops at the first non-flag arg, so flags placed
	// after IMAGE end up in the trailing args — extract -e/--network the
	// same way run.go does for -p/-e/-v/-l.
	rest := fs.Args()[1:]
	command := make([]string, 0, len(rest))
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		switch {
		case arg == "-e" || arg == "--network":
			if i+1 < len(rest) {
				if arg == "-e" {
					envs = append(envs, rest[i+1])
				} else {
					networks = append(networks, rest[i+1])
				}
				i++
			}
		default:
			command = append(command, arg)
		}
	}

	timeoutDur, err := time.ParseDuration(*timeout)
	if err != nil {
		die("invalid --timeout %q: %v", *timeout, err)
	}

	var deliveryTag gen.DeliveryTag
	switch *delivery {
	case "at-least-once":
		deliveryTag = gen.DeliveryTag_AT_LEAST_ONCE
	case "at-most-once":
		deliveryTag = gen.DeliveryTag_AT_MOST_ONCE
	default:
		die("invalid --delivery %q: want at-least-once or at-most-once", *delivery)
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.CreateCronJob(c, &gen.CreateCronJobRequest{
		Name:             *name,
		Schedule:         *schedule,
		Image:            image,
		Command:          command,
		Env:              []string(envs),
		Networks:         []string(networks),
		InsecureRegistry: *insecureRegistry,
		TimeoutSeconds:   int64(timeoutDur.Seconds()),
		DeliveryTag:      deliveryTag,
	})
	if err != nil {
		die("create cron job: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	report(resp, "created cron job %s (%s)\n", *name, resp.JobId)
}

func cronListCmd(server string, args []string) {
	fs := flag.NewFlagSet("cron list", flag.ExitOnError)
	_ = fs.Parse(args)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.ListCronJobs(c, &gen.ListCronJobsRequest{})
	if err != nil {
		die("list cron jobs: %v", err)
	}
	if emit(resp) {
		return
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSCHEDULE\tIMAGE\tDELIVERY\tPAUSED\tAGE")
	sortByName(resp.Jobs, func(j *gen.CronJobSpec) string { return j.Name })
	for _, job := range resp.Jobs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%t\t%s\n",
			job.Id, job.Name, job.Schedule, job.Image, fmtDeliveryTag(job.DeliveryTag), job.Paused, fmtAge(job.CreatedAt))
	}
	_ = tw.Flush()
}

func cronDeleteCmd(server string, args []string) {
	fs := flag.NewFlagSet("cron delete", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl cron delete JOB_ID [JOB_ID...]")
	}
	_ = fs.Parse(args)

	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "error: at least one JOB_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()

	for _, id := range fs.Args() {
		c, cancel := reqCtx()
		resp, err := client.DeleteCronJob(c, &gen.DeleteCronJobRequest{JobId: id})
		cancel()
		if err != nil {
			die("delete cron job %s: %v", id, err)
		}
		if !resp.Accepted {
			fail(exitRejected, "rejected: %s", resp.Reason)
		}
		report(resp, "deleted %s\n", id)
	}
}

func cronPauseCmd(server string, args []string) {
	cronSetPaused(server, args, "cron pause", true)
}

func cronResumeCmd(server string, args []string) {
	cronSetPaused(server, args, "cron resume", false)
}

func cronSetPaused(server string, args []string, usageName string, paused bool) {
	fs := flag.NewFlagSet(usageName, flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: ctl %s JOB_ID\n", usageName)
	}
	_ = fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "error: exactly one JOB_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	id := fs.Arg(0)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.SetCronJobPaused(c, &gen.SetCronJobPausedRequest{JobId: id, Paused: paused})
	if err != nil {
		die("set cron job paused: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	if paused {
		report(resp, "paused %s\n", id)
	} else {
		report(resp, "resumed %s\n", id)
	}
}

func cronRunNowCmd(server string, args []string) {
	fs := flag.NewFlagSet("cron run-now", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl cron run-now JOB_ID")
	}
	_ = fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "error: exactly one JOB_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	id := fs.Arg(0)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.RunCronJobNow(c, &gen.RunCronJobNowRequest{JobId: id})
	if err != nil {
		die("run cron job now: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	report(resp, "%s\n", resp.FiringId)
}

func cronStatusCmd(server string, args []string) {
	fs := flag.NewFlagSet("cron status", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl cron status JOB_ID")
	}
	_ = fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "error: exactly one JOB_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	id := fs.Arg(0)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.ListCronFirings(c, &gen.ListCronFiringsRequest{JobId: id})
	if err != nil {
		die("list cron firings: %v", err)
	}
	if emit(resp) {
		return
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "SCHEDULED_AT\tNODE\tSTATUS\tATTEMPT\tEXIT_CODE\tDURATION\tAGE")
	var failedOrLost []*gen.CronFiring
	// History reads newest first; firings have no meaningful name.
	slices.SortStableFunc(resp.Firings, func(a, b *gen.CronFiring) int {
		return cmp.Or(cmp.Compare(b.ScheduledAt, a.ScheduledAt), cmp.Compare(b.Attempt, a.Attempt))
	})
	for _, fr := range resp.Firings {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
			time.Unix(fr.ScheduledAt, 0).Format(time.RFC3339), fr.NodeId, fmtFiringStatus(fr.Status),
			fr.Attempt, fr.ExitCode, time.Duration(fr.DurationMs)*time.Millisecond, fmtAge(fr.ClaimedAt))
		if fr.Status == gen.FiringStatus_FIRING_FAILED || fr.Status == gen.FiringStatus_FIRING_LOST {
			failedOrLost = append(failedOrLost, fr)
		}
	}
	_ = tw.Flush()

	// Errors propagate verbatim — no truncation beyond what the FSM already
	// bounds the output tail to.
	for _, fr := range failedOrLost {
		fmt.Printf("\n--- %s (%s) ---\n", time.Unix(fr.ScheduledAt, 0).Format(time.RFC3339), fmtFiringStatus(fr.Status))
		if fr.Error != "" {
			fmt.Println(fr.Error)
		}
		if fr.OutputTail != "" {
			fmt.Println(strings.TrimRight(fr.OutputTail, "\n"))
		}
	}
}

func fmtDeliveryTag(d gen.DeliveryTag) string {
	switch d {
	case gen.DeliveryTag_AT_LEAST_ONCE:
		return "at-least-once"
	case gen.DeliveryTag_AT_MOST_ONCE:
		return "at-most-once"
	default:
		return "unknown"
	}
}

func fmtFiringStatus(s gen.FiringStatus) string {
	switch s {
	case gen.FiringStatus_FIRING_CLAIMED:
		return "claimed"
	case gen.FiringStatus_FIRING_RUNNING:
		return "running"
	case gen.FiringStatus_FIRING_SUCCEEDED:
		return "succeeded"
	case gen.FiringStatus_FIRING_FAILED:
		return "failed"
	case gen.FiringStatus_FIRING_LOST:
		return "lost"
	default:
		return "unknown"
	}
}
