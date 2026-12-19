package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
)

type registryInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Username  string `json:"username"`
	CreatedAt int64  `json:"created_at"`
	// PasswordIn is "openbao", "cluster" (the cluster state, because OpenBao is not configured) or "none".
	PasswordIn string `json:"password_in"`
}

func registryCmd(webBase string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl registry <list|add|update|rm> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		registryListCmd(webBase)
	case "add":
		registryAddCmd(webBase, rest)
	case "update":
		registryUpdateCmd(webBase, rest)
	case "rm", "remove", "delete":
		registryRemoveCmd(webBase, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl registry: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func fetchRegistries(webBase string) []registryInfo {
	raw, err := webGet(webBase, "/api/registries")
	if err != nil {
		fail(exitError, "list registries: %v", err)
	}
	var list []registryInfo
	if err := json.Unmarshal(raw, &list); err != nil {
		die("decode registries: %v", err)
	}
	return list
}

func findRegistry(webBase, name string) registryInfo {
	for _, r := range fetchRegistries(webBase) {
		if r.Name == name || r.ID == name {
			return r
		}
	}
	fail(exitNotFound, "no registry named %q (see ctl registry list)", name)
	return registryInfo{}
}

// passwordWhere words where a registry's password is kept.
func passwordWhere(in string) string {
	switch in {
	case "openbao":
		return "in OpenBao"
	case "cluster":
		return "in cluster state (no OpenBao)"
	}
	return "none"
}

func registryListCmd(webBase string) {
	if jsonOutput {
		raw, err := webGet(webBase, "/api/registries")
		if err != nil {
			fail(exitError, "list registries: %v", err)
		}
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	list := fetchRegistries(webBase)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tURL\tUSERNAME\tPASSWORD\tCREATED")
	for _, r := range list {
		user := r.Username
		if user == "" {
			user = "— (anonymous)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.URL, user, passwordWhere(r.PasswordIn), fmtWhen(r.CreatedAt, "—"))
	}
	_ = tw.Flush()
}

// readPassword takes a password from --password-file or, with --password-stdin,
// from standard input. There is deliberately no --password flag: an argument is
// visible to every user on the machine in the process list and is kept in shell
// history.
func readPassword(stdin bool, file string) (string, error) {
	var r io.Reader
	switch {
	case stdin && file != "":
		return "", fmt.Errorf("use only one of --password-stdin and --password-file")
	case stdin:
		r = os.Stdin
	case file != "":
		f, err := os.Open(file)
		if err != nil {
			return "", err
		}
		defer f.Close()
		r = f
	default:
		return "", nil
	}
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func registryAddCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("registry add", flag.ExitOnError)
	url := fs.String("url", "", "registry address, e.g. https://ghcr.io (required)")
	user := fs.String("username", "", "username; leave out for a registry that needs none")
	stdin := fs.Bool("password-stdin", false, "read the password (or token) from standard input")
	file := fs.String("password-file", "", "read the password (or token) from a file")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl registry add NAME --url URL [--username USER (--password-stdin | --password-file FILE)]\n"+
			"Every node uses this login to pull images from the registry, so nobody has to run nerdctl login on each node.\n"+
			"Use a token that can only read images.")
		fs.PrintDefaults()
	}
	name, flags := splitLeadingArg(args)
	_ = fs.Parse(flags)
	if name == "" || *url == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	pw, err := readPassword(*stdin, *file)
	if err != nil {
		fail(exitUsage, "read password: %v", err)
	}
	if (*user == "") != (pw == "") {
		fail(exitUsage, "give both --username and a password (--password-stdin or --password-file), or neither")
	}
	body, _ := json.Marshal(map[string]string{"name": name, "url": *url, "username": *user, "password": pw})
	raw, err := webPost(webBase, "/api/registries", "application/json", body)
	if err != nil {
		fail(exitError, "add registry: %v", err)
	}
	var r registryInfo
	_ = json.Unmarshal(raw, &r)
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	fmt.Printf("added registry %s (%s); password %s\n", r.Name, r.URL, passwordWhere(r.PasswordIn))
	if r.PasswordIn == "cluster" {
		fmt.Println("note: OpenBao is not configured, so the password is kept in the cluster state, readable by every node. Configure OpenBao and run ctl registry update NAME --password-stdin to move it.")
	}
}

func registryUpdateCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("registry update", flag.ExitOnError)
	url := fs.String("url", "", "new address")
	user := fs.String("username", "", "new username (default: keep the current one)")
	stdin := fs.Bool("password-stdin", false, "read the new password from standard input")
	file := fs.String("password-file", "", "read the new password from a file")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl registry update NAME [--url URL] [--username USER] [--password-stdin | --password-file FILE]")
		fs.PrintDefaults()
	}
	name, flags := splitLeadingArg(args)
	_ = fs.Parse(flags)
	if name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	pw, err := readPassword(*stdin, *file)
	if err != nil {
		fail(exitUsage, "read password: %v", err)
	}
	cur := findRegistry(webBase, name)
	// The server replaces the username on every update, so an omitted one must
	// be sent back as it is, or the update would clear it.
	username := cur.Username
	if *user != "" {
		username = *user
	}
	body, _ := json.Marshal(map[string]string{"url": *url, "username": username, "password": pw})
	raw, err := webPost(webBase, "/api/registries/"+cur.ID+"/update", "application/json", body)
	if err != nil {
		fail(exitError, "update registry: %v", err)
	}
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	fmt.Printf("updated registry %s\n", cur.Name)
}

func registryRemoveCmd(webBase string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl registry rm NAME [NAME...]")
		os.Exit(exitUsage)
	}
	for _, name := range args {
		r := findRegistry(webBase, name)
		raw, err := webPost(webBase, "/api/registries/"+r.ID+"/delete", "application/json", nil)
		if err != nil {
			fail(exitError, "remove registry %s: %v", name, err)
		}
		if jsonOutput {
			fmt.Println(strings.TrimSpace(string(raw)))
			continue
		}
		fmt.Printf("removed registry %s\n", r.Name)
	}
}

// splitLeadingArg separates a leading positional argument from the flags after
// it, because the flag package stops reading at the first non-flag.
func splitLeadingArg(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// passwordFromFile reads a password for an MCP tool. An empty path means none.
func passwordFromFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	pw, err := readPassword(false, path)
	if err != nil {
		return "", fmt.Errorf("read password_file: %w", err)
	}
	return pw, nil
}
