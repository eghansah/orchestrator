package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func secretCmd(server string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl secret <list|create|delete|set|unset> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		secretListCmd(server, rest)
	case "create":
		secretCreateCmd(server, rest)
	case "delete":
		secretDeleteCmd(server, rest)
	case "set":
		secretSetCmd(server, rest)
	case "unset":
		secretUnsetCmd(server, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl secret: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func secretListCmd(server string, args []string) {
	fs := flag.NewFlagSet("secret list", flag.ExitOnError)
	_ = fs.Parse(args)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.ListSecrets(c, &gen.ListSecretsRequest{})
	if err != nil {
		die("list secrets: %v", err)
	}
	if emit(resp) {
		return
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tAGE")
	sortByName(resp.Secrets, func(s *gen.Secret) string { return s.Name })
	for _, s := range resp.Secrets {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", s.Id, s.Name, fmtAge(s.CreatedAt))
	}
	_ = tw.Flush()
}

func secretCreateCmd(server string, args []string) {
	fs := flag.NewFlagSet("secret create", flag.ExitOnError)
	name := fs.String("name", "", "unique secret name (required)")
	value := fs.String("value", "", "plaintext secret value")
	valueFile := fs.String("value-file", "", "read secret value from file (alternative to --value)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl secret create --name NAME (--value VALUE | --value-file FILE)")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if *name == "" {
		fmt.Fprintln(os.Stderr, "error: --name is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	val := *value
	if *valueFile != "" {
		data, err := os.ReadFile(*valueFile)
		if err != nil {
			die("read value file: %v", err)
		}
		val = string(data)
	}
	if val == "" {
		fmt.Fprintln(os.Stderr, "error: --value or --value-file is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.CreateSecret(c, &gen.CreateSecretRequest{Name: *name, Value: val})
	if err != nil {
		die("create secret: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	report(resp, "created secret %s (%s)\n", *name, resp.SecretId)
}

func secretDeleteCmd(server string, args []string) {
	fs := flag.NewFlagSet("secret delete", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl secret delete SECRET_ID [SECRET_ID...]")
	}
	_ = fs.Parse(args)

	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "error: at least one SECRET_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()

	for _, id := range fs.Args() {
		c, cancel := reqCtx()
		resp, err := client.DeleteSecret(c, &gen.DeleteSecretRequest{SecretId: id})
		cancel()
		if err != nil {
			die("delete secret %s: %v", id, err)
		}
		if !resp.Accepted {
			fail(exitRejected, "rejected: %s", resp.Reason)
		}
		report(resp, "deleted %s\n", id)
	}
}

// secretSetCmd creates or replaces a workload's own secret. Global secrets use
// "secret create".
func secretSetCmd(server string, args []string) {
	fs := flag.NewFlagSet("secret set", flag.ExitOnError)
	workload := fs.String("workload", "", "container or stack name (required)")
	service := fs.String("service", "", "compose service (stacks only)")
	name := fs.String("name", "", "secret name, and its file name under /run/secrets (required)")
	value := fs.String("value", "", "plaintext value (visible in shell history; prefer --value-file)")
	valueFile := fs.String("value-file", "", "read the value from a file, or - for standard input")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl secret set --workload NAME [--service SERVICE] --name SECRET (--value-file FILE|- | --value VALUE)")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *workload == "" || *name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}

	val := *value
	if *valueFile != "" {
		var data []byte
		var err error
		if *valueFile == "-" {
			data, err = io.ReadAll(os.Stdin)
		} else {
			data, err = os.ReadFile(*valueFile)
		}
		if err != nil {
			die("read value: %v", err)
		}
		val = string(data)
	}
	if val == "" {
		die("--value or --value-file is required")
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	if _, err := client.SetWorkloadSecret(c, &gen.SetWorkloadSecretRequest{
		Workload: *workload, Service: *service, Name: *name, Value: val,
	}); err != nil {
		die("set secret: %v", err)
	}
	report(nil, "secret %s set for %s; running instances pick it up when redeployed\n", *name, *workload)
}

// secretUnsetCmd permanently removes a workload's own secret.
func secretUnsetCmd(server string, args []string) {
	fs := flag.NewFlagSet("secret unset", flag.ExitOnError)
	workload := fs.String("workload", "", "container or stack name (required)")
	service := fs.String("service", "", "compose service (stacks only)")
	name := fs.String("name", "", "secret name (required)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl secret unset --workload NAME [--service SERVICE] --name SECRET")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *workload == "" || *name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	if _, err := client.DeleteWorkloadSecret(c, &gen.DeleteWorkloadSecretRequest{
		Workload: *workload, Service: *service, Name: *name,
	}); err != nil {
		die("unset secret: %v", err)
	}
	report(nil, "secret %s deleted from %s\n", *name, *workload)
}
