package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

type tokenInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	Owner     string `json:"owner"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at"`
	Current   bool   `json:"current"`
	Token     string `json:"token,omitempty"`
}

func tokenCmd(webBase string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl token <list|create|revoke> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		tokenListCmd(webBase)
	case "create":
		tokenCreateCmd(webBase, rest)
	case "revoke":
		tokenRevokeCmd(webBase, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl token: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func fmtWhen(unix int64, none string) string {
	if unix == 0 {
		return none
	}
	return time.Unix(unix, 0).Format("2006-01-02")
}

func tokenListCmd(webBase string) {
	raw, err := webGet(webBase, "/api/tokens")
	if err != nil {
		fail(exitError, "list tokens: %v", err)
	}
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	var list []tokenInfo
	if err := json.Unmarshal(raw, &list); err != nil {
		die("decode tokens: %v", err)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "\tID\tNAME\tROLE\tOWNER\tCREATED\tEXPIRES")
	for _, t := range list {
		mark := ""
		if t.Current {
			mark = "*"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", mark, t.ID, t.Name, t.Role, t.Owner, fmtWhen(t.CreatedAt, "—"), fmtWhen(t.ExpiresAt, "never"))
	}
	_ = tw.Flush()
}

// tokenCreateCmd makes a token for automation (CI, a script, an agent). For a
// person's own machine, ctl login does this and saves the result.
func tokenCreateCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("token create", flag.ExitOnError)
	name := fs.String("name", "", "what the token is for (shown in ctl token list)")
	role := fs.String("role", "admin", "admin, or readonly (ctl read commands only)")
	days := fs.Int("expires-days", 90, "days until it expires; 0 = never")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl token create --name NAME [--role admin|readonly] [--expires-days 90]\nThe secret is printed once; copy it now.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	raw := postJSON(webBase, "/api/tokens", map[string]any{"name": *name, "role": *role, "expires_days": *days})
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	var t tokenInfo
	if err := json.Unmarshal(raw, &t); err != nil {
		die("decode token: %v", err)
	}
	fmt.Fprintf(os.Stderr, "Token %s (%s, expires %s). Shown once:\n", t.ID, t.Role, fmtWhen(t.ExpiresAt, "never"))
	fmt.Println(t.Token)
}

func tokenRevokeCmd(webBase string, args []string) {
	id, _ := splitName(args)
	if id == "" {
		fmt.Fprintln(os.Stderr, "Usage: ctl token revoke ID")
		os.Exit(exitUsage)
	}
	_, code, err := webDo(http.MethodPost, webBase, "/api/tokens/"+id+"/revoke", adminToken, "", nil)
	switch {
	case err == nil:
		report(nil, "token %s revoked\n", id)
	case code == http.StatusNotFound:
		fail(exitNotFound, "token %s not found", id)
	default:
		fail(exitError, "revoke token: %v", err)
	}
}
