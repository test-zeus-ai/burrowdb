package apis

import (
	"testing"
	"time"
)

func TestShutdownTimeoutDefaultsToOneSecondAndFollowsTheEnvironment(t *testing.T) {
	t.Setenv("PB_SHUTDOWN_TIMEOUT", "")
	if got := shutdownTimeout(); got != time.Second {
		t.Fatalf("default: %v", got)
	}
	t.Setenv("PB_SHUTDOWN_TIMEOUT", "25s")
	if got := shutdownTimeout(); got != 25*time.Second {
		t.Fatalf("25s: %v", got)
	}
	for _, bad := range []string{"soon", "-3s", "0"} {
		t.Setenv("PB_SHUTDOWN_TIMEOUT", bad)
		if got := shutdownTimeout(); got != time.Second {
			t.Fatalf("%q must fall back to the default, got %v", bad, got)
		}
	}
}
