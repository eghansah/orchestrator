package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// docCommand describes a ctl subcommand whose documented examples are checked
// against the flags its source actually defines.
type docCommand struct {
	prefix   string   // command text as written in docs
	file     string   // source file in cmd/ctl
	fn       string   // function that defines the flag set
	required []string // flags every example must pass
}

var docCommands = []docCommand{
	{"ctl ingress create", "ingress.go", "ingressCreateCmd", []string{"fqdn", "port"}},
	{"ctl service create", "service.go", "serviceCreateCmd", []string{"name", "fqdn", "port"}},
	{"ctl logs", "logs.go", "logsCmd", nil},
}

var (
	flagDefRe = regexp.MustCompile(`fs\.(?:String|Bool|Uint|Int|Duration)(?:Var)?\(\s*(?:&\w+,\s*)?"([a-z][a-z-]*)"`)
	flagUseRe = regexp.MustCompile(`(?:^|\s)--([a-z][a-z-]*)`)
)

// definedFlags returns the flag names declared inside function fn of a source file.
func definedFlags(t *testing.T, file, fn string) map[string]bool {
	t.Helper()
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	i := strings.Index(body, "func "+fn+"(")
	if i < 0 {
		t.Fatalf("%s: function %s not found", file, fn)
	}
	body = body[i:]
	if j := strings.Index(body[1:], "\nfunc "); j >= 0 {
		body = body[:j+1]
	}
	out := map[string]bool{}
	for _, m := range flagDefRe.FindAllStringSubmatch(body, -1) {
		out[m[1]] = true
	}
	if len(out) == 0 {
		t.Fatalf("%s: no flags found in %s", file, fn)
	}
	return out
}

// TestDocumentedCommandsMatchCLI fails when a fenced example in the README or
// docs uses a flag the command does not define, or omits a required one.
func TestDocumentedCommandsMatchCLI(t *testing.T) {
	files := []string{"../../README.md"}
	more, _ := filepath.Glob("../../docs/*.md")
	files = append(files, more...)

	flags := map[string]map[string]bool{}
	for _, c := range docCommands {
		flags[c.prefix] = definedFlags(t, c.file, c.fn)
	}

	checked := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		inFence := false
		for n, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "```") {
				inFence = !inFence
				continue
			}
			if !inFence {
				continue
			}
			cmdLine := strings.TrimSpace(line)
			for _, c := range docCommands {
				if !strings.HasPrefix(cmdLine, c.prefix+" ") && cmdLine != c.prefix {
					continue
				}
				checked++
				used := map[string]bool{}
				for _, m := range flagUseRe.FindAllStringSubmatch(cmdLine, -1) {
					used[m[1]] = true
					if !flags[c.prefix][m[1]] {
						t.Errorf("%s:%d: %q uses unknown flag --%s", filepath.Base(f), n+1, c.prefix, m[1])
					}
				}
				for _, r := range c.required {
					if !used[r] {
						t.Errorf("%s:%d: %q example is missing required --%s", filepath.Base(f), n+1, c.prefix, r)
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no documented examples found; the docs check is not exercising anything")
	}
}

// --server is a global flag: after "login" it is rejected. No message, doc or
// script may suggest that order.
func TestLoginHintsPutServerFirst(t *testing.T) {
	var files []string
	for _, pattern := range []string{"*.go", "../../README.md", "../../docs/*.md", "../../scripts/*.sh"} {
		more, err := filepath.Glob(pattern)
		if err != nil || len(more) == 0 {
			t.Fatalf("%s: %d files, %v", pattern, len(more), err)
		}
		files = append(files, more...)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for n, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "ctl login --server") {
				t.Errorf("%s:%d: --server must come before login: %s", f, n+1, strings.TrimSpace(line))
			}
		}
	}
}
