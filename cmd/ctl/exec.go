package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

const execUsage = "Usage: ctl exec [--service NAME] [-i] [--timeout DURATION] WORKLOAD -- COMMAND [ARG...]"

func execCmd(server string, args []string) {
	fs := flag.NewFlagSet("exec", flag.ExitOnError)
	service := fs.String("service", "", "compose service to run in")
	stdin := fs.Bool("i", false, "send this command's standard input to it (at most 2 MiB)")
	timeout := fs.Duration("timeout", time.Minute, "how long the command may run (at most 10m)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, execUsage)
		fmt.Fprintln(os.Stderr, "  Runs a one-off command in a running workload and exits with its exit code.")
		fmt.Fprintln(os.Stderr, "  There is no terminal, so the command must not prompt. Needs the admin token.")
		fs.PrintDefaults()
	}
	workload, command, err := parseExec(fs, args)
	if err != nil || *timeout <= 0 || *timeout > 10*time.Minute {
		if err == nil {
			err = fmt.Errorf("--timeout must be more than 0 and at most 10m")
		}
		fmt.Fprintln(os.Stderr, "error: "+err.Error())
		fs.Usage()
		os.Exit(exitUsage)
	}
	var input []byte
	if *stdin {
		input, err = io.ReadAll(io.LimitReader(os.Stdin, 2<<20+1))
		if err != nil {
			die("read standard input: %v", err)
		}
		if len(input) > 2<<20 {
			fail(exitUsage, "standard input is limited to 2 MiB")
		}
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := context.WithTimeout(context.Background(), *timeout+30*time.Second)
	defer cancel()
	resp, err := client.ExecWorkload(c, &gen.ExecWorkloadRequest{
		Workload: workload, Service: *service, Command: command, Stdin: input,
		TimeoutSeconds: uint32(max(1, timeout.Seconds())),
	})
	if err != nil {
		die("exec in %s: %v", workload, err)
	}
	if jsonOutput {
		// Text, not protojson's base64: this is for reading.
		out, _ := json.Marshal(map[string]any{
			"stdout": string(resp.Stdout), "stderr": string(resp.Stderr), "exit_code": resp.ExitCode,
			"container": resp.Container, "node_id": resp.NodeId, "truncated": resp.Truncated,
		})
		fmt.Println(string(out))
	} else {
		_, _ = os.Stdout.Write(resp.Stdout)
		_, _ = os.Stderr.Write(resp.Stderr)
		if resp.Truncated {
			fmt.Fprintln(os.Stderr, "note: the start of the output was dropped to fit")
		}
	}
	os.Exit(int(resp.ExitCode))
}

// parseExec reads "[flags] WORKLOAD -- COMMAND...". Flags may also follow the
// workload; everything after "--" belongs to the command.
func parseExec(fs *flag.FlagSet, args []string) (workload string, command []string, err error) {
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep == len(args)-1 {
		return "", nil, fmt.Errorf("put the command after --")
	}
	rest := args[:sep]
	for {
		if err := fs.Parse(rest); err != nil {
			return "", nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		if workload != "" {
			return "", nil, fmt.Errorf("exactly one WORKLOAD is required")
		}
		workload, rest = fs.Arg(0), fs.Args()[1:]
	}
	if workload == "" {
		return "", nil, fmt.Errorf("exactly one WORKLOAD is required")
	}
	return workload, args[sep+1:], nil
}
