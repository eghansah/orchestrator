package main

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

// deletedCmd manages Deleted items: deleted definitions, and the secrets kept
// from removed workloads.
func deletedCmd(server string, args []string) {
	usage := func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl deleted list\n       ctl deleted restore NAME\n       ctl deleted delete NAME   (purged after 30 days)")
		os.Exit(exitUsage)
	}
	if len(args) == 0 || (args[0] != "list" && len(args) != 2) {
		usage()
	}
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	switch args[0] {
	case "list":
		resp, err := client.ListDeletedItems(c, &gen.ListDeletedItemsRequest{})
		if err != nil {
			die("list deleted items: %v", err)
		}
		if emit(resp) {
			return
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "NAME\tTYPE\tDELETED\tPURGED ON\tSECRETS")
		for _, item := range resp.Items {
			kind, purge := "workload", "-"
			if item.Definition {
				kind = "definition"
			}
			if item.PurgeAt != 0 {
				purge = day(item.PurgeAt)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", item.Name, kind, day(item.DeletedAt), purge, strings.Join(item.Secrets, ","))
		}
		_ = tw.Flush()
	case "restore":
		if _, err := client.RestoreDeletedItem(c, &gen.RestoreDeletedItemRequest{Name: args[1]}); err != nil {
			die("restore: %v", err)
		}
		report(nil, "restored %s\n", args[1])
	case "delete":
		resp, err := client.DeleteDeletedItem(c, &gen.DeleteDeletedItemRequest{Name: args[1]})
		if err != nil {
			die("delete: %v", err)
		}
		report(resp, "%s will be permanently deleted on %s; it can be restored until then\n", args[1], day(resp.PurgeAt))
	default:
		usage()
	}
}

func day(unix int64) string { return time.Unix(unix, 0).Format("2006-01-02") }
