package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// domainInfo is the subset of the web console's domain JSON that ctl shows.
type domainInfo struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Enabled           bool   `json:"enabled"`
	CertificateSource string `json:"certificate_source"`
	CertExpiresAt     int64  `json:"cert_expires_at"`
	CSR               string `json:"csr"`
	ACME              *struct {
		Email       string `json:"email"`
		Directory   string `json:"directory"`
		Pending     bool   `json:"pending"`
		Failures    uint32 `json:"failures"`
		LastError   string `json:"last_error"`
		LastAttempt int64  `json:"last_attempt"`
		RetryAfter  int64  `json:"retry_after"`
	} `json:"acme"`
}

func domainCmd(webBase string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl domain <list|status|create|cert|renew|csr|import-cert> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		domainListCmd(webBase, rest)
	case "status":
		domainStatusCmd(webBase, rest)
	case "create":
		domainCreateCmd(webBase, rest)
	case "cert":
		domainCertCmd(webBase, rest)
	case "renew":
		domainRenewCmd(webBase, rest)
	case "csr":
		domainCSRCmd(webBase, rest)
	case "import-cert":
		domainImportCertCmd(webBase, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl domain: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func listDomains(webBase string) ([]domainInfo, []byte) {
	raw, err := webGet(webBase, "/api/domains")
	if err != nil {
		die("list domains: %v", err)
	}
	var out []domainInfo
	if err := json.Unmarshal(raw, &out); err != nil {
		die("decode domains: %v", err)
	}
	return out, raw
}

func findDomain(webBase, name string) domainInfo {
	domains, _ := listDomains(webBase)
	for _, d := range domains {
		if strings.EqualFold(d.Name, name) {
			return d
		}
	}
	fail(exitNotFound, "domain %q not found", name)
	return domainInfo{}
}

func domainSourceLabel(d domainInfo) string {
	switch d.CertificateSource {
	case "acme":
		return "acme"
	case "openbao":
		return "openbao"
	}
	return "manual"
}

func fmtExpiry(unix int64) string {
	if unix == 0 {
		return "—"
	}
	t := time.Unix(unix, 0)
	return fmt.Sprintf("%s (%dd)", t.Format("2006-01-02"), int(time.Until(t).Hours()/24))
}

func domainListCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("domain list", flag.ExitOnError)
	_ = fs.Parse(args)
	domains, raw := listDomains(webBase)
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSOURCE\tENABLED\tEXPIRES")
	for _, d := range domains {
		fmt.Fprintf(tw, "%s\t%s\t%v\t%s\n", d.Name, domainSourceLabel(d), d.Enabled, fmtExpiry(d.CertExpiresAt))
	}
	_ = tw.Flush()
}

// acmeDone reports whether the certificate has been issued, and the failure to
// show when the last attempt did not work.
func acmeDone(d domainInfo) (done bool, failure string) {
	if d.ACME == nil {
		return true, ""
	}
	if d.ACME.LastError != "" {
		return false, d.ACME.LastError
	}
	return !d.ACME.Pending, ""
}

func domainStatusCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("domain status", flag.ExitOnError)
	wait := fs.Bool("wait", false, "wait until the ACME certificate is issued (exit 7 on a failed attempt)")
	timeout := fs.Duration("timeout", 3*time.Minute, "how long --wait waits")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl domain status NAME [--wait] [--timeout 3m]")
		fs.PrintDefaults()
	}
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	deadline := time.Now().Add(*timeout)
	for {
		d := findDomain(webBase, name)
		done, failure := acmeDone(d)
		if !*wait || done || failure != "" || time.Now().After(deadline) {
			printDomainStatus(d)
			switch {
			case !*wait || (done && failure == ""):
			case failure != "":
				fail(exitFailed, "certificate for %s was not issued: %s", d.Name, failure)
			default:
				fail(exitWaiting, "certificate for %s is still pending", d.Name)
			}
			return
		}
		time.Sleep(3 * time.Second)
	}
}

func printDomainStatus(d domainInfo) {
	if jsonOutput {
		out, _ := json.Marshal(d)
		fmt.Println(string(out))
		return
	}
	fmt.Printf("name:     %s\nsource:   %s\nenabled:  %v\nexpires:  %s\n", d.Name, domainSourceLabel(d), d.Enabled, fmtExpiry(d.CertExpiresAt))
	if d.ACME == nil {
		return
	}
	state := "issued"
	if d.ACME.Pending {
		state = "waiting for the leader to issue it"
	}
	fmt.Printf("acme:     %s\nemail:    %s\nca:       %s\n", state, d.ACME.Email, d.ACME.Directory)
	if d.ACME.LastError != "" {
		fmt.Printf("failed:   %s (%d in a row)\n", d.ACME.LastError, d.ACME.Failures)
		if d.ACME.RetryAfter != 0 {
			fmt.Printf("retry at: %s\n", time.Unix(d.ACME.RetryAfter, 0).Format(time.RFC3339))
		}
	}
}

// splitName takes the leading positional name so flags may follow it.
func splitName(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

type acmeFlags struct {
	acme, staging, acceptTOS bool
	email, directory         string
}

func (a *acmeFlags) register(fs *flag.FlagSet) {
	fs.BoolVar(&a.acme, "acme", false, "get and renew the certificate from an ACME CA (Let's Encrypt) over HTTP-01")
	fs.StringVar(&a.email, "email", "", "ACME account email")
	fs.BoolVar(&a.staging, "staging", false, "use Let's Encrypt staging (untrusted certificates, generous limits)")
	fs.StringVar(&a.directory, "directory", "", "ACME directory URL (default: Let's Encrypt production)")
	fs.BoolVar(&a.acceptTOS, "accept-tos", false, "accept the CA's terms of service")
}

func (a *acmeFlags) body() map[string]any {
	return map[string]any{"enabled": true, "email": a.email, "staging": a.staging, "directory": a.directory, "accept_tos": a.acceptTOS}
}

func postJSON(webBase, path string, v any) []byte {
	body, _ := json.Marshal(v)
	raw, err := webPost(webBase, path, "application/json", body)
	if err != nil {
		code := exitError
		if strings.HasPrefix(err.Error(), "HTTP 400") || strings.HasPrefix(err.Error(), "HTTP 409") {
			code = exitRejected
		}
		fail(code, "%v", err)
	}
	return raw
}

func domainCreateCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("domain create", flag.ExitOnError)
	var a acmeFlags
	a.register(fs)
	cert := fs.String("cert", "", "certificate PEM file (with --key); omit both for a self-signed certificate")
	key := fs.String("key", "", "private key PEM file")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl domain create NAME [--cert FILE --key FILE | --acme --email EMAIL --accept-tos [--staging]]")
		fs.PrintDefaults()
	}
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	req := map[string]any{"name": name}
	switch {
	case a.acme:
		req["certificate_source"] = "acme"
		req["acme"] = a.body()
	case *cert != "" || *key != "":
		c, err1 := os.ReadFile(*cert)
		k, err2 := os.ReadFile(*key)
		if err1 != nil || err2 != nil {
			fail(exitUsage, "--cert and --key must both be readable files")
		}
		req["tls_cert"], req["tls_key"] = string(c), string(k)
	}
	raw := postJSON(webBase, "/api/domains", req)
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	if a.acme {
		fmt.Printf("domain %s created; the certificate is requested within a minute.\nFollow it with: ctl domain status %s --wait\n", name, name)
		return
	}
	fmt.Printf("domain %s created\n", name)
}

func domainCertCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("domain cert", flag.ExitOnError)
	var a acmeFlags
	a.register(fs)
	off := fs.Bool("off", false, "stop ACME management and keep the current certificate")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl domain cert NAME --acme --email EMAIL --accept-tos [--staging | --directory URL]\n       ctl domain cert NAME --off")
		fs.PrintDefaults()
	}
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" || (a.acme == *off) {
		fs.Usage()
		os.Exit(exitUsage)
	}
	d := findDomain(webBase, name)
	body := a.body()
	if *off {
		body = map[string]any{"enabled": false}
	}
	raw := postJSON(webBase, "/api/domains/"+d.ID+"/acme", body)
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	if *off {
		fmt.Printf("%s is no longer managed by ACME; its current certificate stays\n", d.Name)
		return
	}
	fmt.Printf("%s will get a certificate within a minute.\nFollow it with: ctl domain status %s --wait\n", d.Name, d.Name)
}

func domainRenewCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("domain renew", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "Usage: ctl domain renew NAME") }
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	d := findDomain(webBase, name)
	raw := postJSON(webBase, "/api/domains/"+d.ID+"/renew", map[string]any{})
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	fmt.Printf("renewal of %s requested; follow it with: ctl domain status %s --wait\n", d.Name, d.Name)
}

// domainCSRCmd prints the domain's certificate signing request, for a CA to
// sign. The matching private key stays in the cluster.
func domainCSRCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("domain csr", flag.ExitOnError)
	output := fs.String("output", "", "write the CSR to this file instead of stdout")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl domain csr NAME [--output FILE]")
		fs.PrintDefaults()
	}
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	d := findDomain(webBase, name)
	if d.CSR == "" {
		fail(exitRejected, "domain %s has no certificate signing request (certificates issued by OpenBao or ACME have none, and older domains need their keys regenerated in the web console)", d.Name)
	}
	if *output != "" {
		if err := os.WriteFile(*output, []byte(d.CSR), 0o644); err != nil {
			fail(exitError, "write %s: %v", *output, err)
		}
		if jsonOutput {
			fmt.Printf("{\"name\":%q,\"file\":%q}\n", d.Name, *output)
		} else {
			fmt.Fprintf(os.Stderr, "CSR for %s written to %s\n", d.Name, *output)
		}
		return
	}
	if jsonOutput {
		out, _ := json.Marshal(map[string]string{"name": d.Name, "csr": d.CSR})
		fmt.Println(string(out))
		return
	}
	fmt.Print(d.CSR)
}

// domainImportCertCmd installs a certificate signed from the domain's CSR. The
// server checks it against the stored private key and the domain name.
func domainImportCertCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("domain import-cert", flag.ExitOnError)
	cert := fs.String("cert", "", "signed certificate PEM file, leaf first, with the chain (- for stdin)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl domain import-cert NAME --cert FILE")
		fs.PrintDefaults()
	}
	name, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if name == "" || *cert == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	var pemData []byte
	var err error
	if *cert == "-" {
		pemData, err = io.ReadAll(os.Stdin)
	} else {
		pemData, err = os.ReadFile(*cert)
	}
	if err != nil {
		fail(exitUsage, "read certificate: %v", err)
	}
	d := findDomain(webBase, name)
	raw := postJSON(webBase, "/api/domains/"+d.ID+"/import-cert", map[string]string{"tls_cert": string(pemData)})
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	fmt.Printf("certificate for %s installed\n", d.Name)
}
