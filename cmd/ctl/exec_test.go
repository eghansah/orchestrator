package main

import (
	"flag"
	"io"
	"slices"
	"testing"
)

func TestParseExec(t *testing.T) {
	parse := func(args ...string) (string, []string, string, error) {
		fs := flag.NewFlagSet("exec", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		service := fs.String("service", "", "")
		w, c, err := parseExec(fs, args)
		return w, c, *service, err
	}
	w, c, s, err := parse("app", "--service", "web", "--", "manage", "--", "--admin")
	if err != nil || w != "app" || s != "web" || !slices.Equal(c, []string{"manage", "--", "--admin"}) {
		t.Fatal(w, c, s, err)
	}
	for _, bad := range [][]string{{"app", "ls"}, {"app", "--"}, {"--", "ls"}, {"a", "b", "--", "ls"}} {
		if _, _, _, err := parse(bad...); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
