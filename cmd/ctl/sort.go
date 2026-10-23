package main

import (
	"slices"
	"strings"
)

// sortByName orders table rows alphabetically (case-insensitively) by key,
// matching the web console. Server responses come from maps, so their order
// is otherwise random from one call to the next.
func sortByName[T any](rows []T, key func(T) string) {
	slices.SortStableFunc(rows, func(a, b T) int {
		return strings.Compare(strings.ToLower(key(a)), strings.ToLower(key(b)))
	})
}
