package main

import (
	"slices"
	"testing"
)

func TestSortByNameIsCaseInsensitive(t *testing.T) {
	rows := []string{"web", "API", "db", "Cache"}
	sortByName(rows, func(s string) string { return s })
	if want := []string{"API", "Cache", "db", "web"}; !slices.Equal(rows, want) {
		t.Fatalf("got %v, want %v", rows, want)
	}
}
