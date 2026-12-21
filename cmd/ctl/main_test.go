package main

import (
	"os"
	"regexp"
	"testing"
)

// Every command main dispatches is listed in the help exactly once.
func TestUsageListsEveryCommandOnce(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]int{}
	for _, m := range regexp.MustCompile(`(?m)^  ([a-z]+) +[A-Z]`).FindAllStringSubmatch(string(src), -1) {
		listed[m[1]]++
	}
	for _, m := range regexp.MustCompile(`(?m)^\tcase "([a-z]+)"`).FindAllStringSubmatch(string(src), -1) {
		if name := m[1]; name != "help" && listed[name] != 1 {
			t.Errorf("command %q is listed %d times in the help, want 1", name, listed[name])
		}
	}
}
