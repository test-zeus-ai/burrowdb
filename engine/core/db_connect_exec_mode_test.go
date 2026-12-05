package core

import (
	"net/url"
	"testing"
)

// Pooled connections send unnamed statements with a client-cached description. exec is not an option: it sends []byte
// arguments as bytea, which breaks every JSON value written to a jsonb column (the settings row among them).
func TestWithDefaultExecModeIsCacheDescribeUnlessTheURLNamesOne(t *testing.T) {
	if got := withDefaultExecMode(url.Values{}).Get("default_query_exec_mode"); got != "cache_describe" {
		t.Fatalf("default mode = %q", got)
	}
	q := url.Values{"default_query_exec_mode": {"describe_exec"}}
	if got := withDefaultExecMode(q).Get("default_query_exec_mode"); got != "describe_exec" {
		t.Fatalf("a mode named in the URL must be kept, got %q", got)
	}
}
