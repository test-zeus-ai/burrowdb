package search_test

import "testing"

func pgSkip(t testing.TB, reason string) {
	t.Helper()
	t.Skip("PG-SKIP: " + reason)
}
