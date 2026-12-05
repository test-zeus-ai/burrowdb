package cron

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestCronGuardSkipsAndCompletes(t *testing.T) {
	c := New()
	var ran, done atomic.Int32
	c.MustAdd("allowed", "* * * * *", func() { ran.Add(1) })
	c.MustAdd("blocked", "* * * * *", func() { t.Error("blocked job ran") })
	c.SetGuard(func(id string, _ time.Time) (bool, func()) {
		if id == "blocked" {
			return false, nil
		}
		return true, func() { done.Add(1) }
	})
	c.runDue(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	deadline := time.Now().Add(2 * time.Second)
	for done.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ran.Load() != 1 || done.Load() != 1 {
		t.Fatalf("ran=%d done=%d, want 1/1", ran.Load(), done.Load())
	}
}
