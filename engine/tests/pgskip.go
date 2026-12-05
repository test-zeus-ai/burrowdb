package tests

import "testing"

// PGSkip marks a test (or subtest) as intentionally skipped on the Postgres port.
// Every call site is a row in the documented skip list (grep "PG-SKIP").
func PGSkip(t testing.TB, reason string) {
	t.Helper()
	t.Skip("PG-SKIP: " + reason)
}
