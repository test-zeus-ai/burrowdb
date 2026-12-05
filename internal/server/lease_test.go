package server

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pocketbase/dbx"
)

// testDB creates a throwaway database on PB_TEST_POSTGRES_DIRECT_URL (see scripts/pg-test).
func testDB(t *testing.T) *dbx.DB {
	t.Helper()
	direct := os.Getenv("PB_TEST_POSTGRES_DIRECT_URL")
	if direct == "" {
		t.Skip("PB_TEST_POSTGRES_DIRECT_URL not set (source scripts/pg-test/env.sh)")
	}
	admin, err := sql.Open("pgx", direct)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("burrow_lease_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(direct)
	u.Path = "/" + name
	db, err := dbx.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		admin.Close()
	})
	if err := EnsureTable(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestLeaseRunsEachTickOnceAcrossReplicas(t *testing.T) {
	db := testDB(t)
	const replicas = 6
	leasers := make([]*Leaser, replicas)
	for i := range leasers {
		leasers[i] = NewLeaser(func() dbx.Builder { return db }, RoleAll, nil)
	}
	for minute := 0; minute < 3; minute++ {
		tick := time.Date(2026, 1, 1, 10, minute, 0, 0, time.UTC)
		var won atomic.Int32
		var wg sync.WaitGroup
		dones := make(chan func(), replicas)
		for _, l := range leasers {
			wg.Add(1)
			go func(l *Leaser) {
				defer wg.Done()
				if run, done := l.Guard("job_a", tick); run {
					won.Add(1)
					dones <- done
				}
			}(l)
		}
		wg.Wait()
		close(dones)
		if got := won.Load(); got != 1 {
			t.Fatalf("minute %d: %d replicas ran the tick, want exactly 1", minute, got)
		}
		for d := range dones {
			d()
		}
		// The same tick again (a slow clock on another replica) must not run twice.
		for _, l := range leasers {
			if run, done := l.Guard("job_a", tick); run {
				done()
				t.Fatalf("minute %d: tick ran a second time after release", minute)
			}
		}
	}
}

func TestLeaseHeldByARunningJobBlocksTheNextTick(t *testing.T) {
	db := testDB(t)
	a := NewLeaser(func() dbx.Builder { return db }, RoleAll, nil)
	b := NewLeaser(func() dbx.Builder { return db }, RoleAll, nil)
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	run, done := a.Guard("long_job", t0)
	if !run {
		t.Fatal("first claim must win")
	}
	if run, _ := b.Guard("long_job", t0.Add(time.Minute)); run {
		t.Fatal("next tick ran on another replica while the job is still running")
	}
	if run, _ := a.Guard("long_job", t0.Add(time.Minute)); run {
		t.Fatal("next tick ran on the same replica while the job is still running")
	}
	done()
	run2, done2 := b.Guard("long_job", t0.Add(2*time.Minute))
	if !run2 {
		t.Fatal("after release, the next tick must run")
	}
	done2()
}

func TestLeaseOfADeadReplicaExpires(t *testing.T) {
	db := testDB(t)
	dead := NewLeaser(func() dbx.Builder { return db }, RoleAll, nil)
	dead.ttl = 200 * time.Millisecond
	alive := NewLeaser(func() dbx.Builder { return db }, RoleAll, nil)
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	// Claim without the heartbeat and never release: the replica died mid-job.
	if won, err := dead.claim("job_b", t0); err != nil || !won {
		t.Fatalf("claim must win: %v %v", won, err)
	}
	if run, _ := alive.Guard("job_b", t0.Add(time.Minute)); run {
		t.Fatal("lease still valid, must not run")
	}
	time.Sleep(300 * time.Millisecond)
	run, done := alive.Guard("job_b", t0.Add(2*time.Minute))
	if !run {
		t.Fatal("expired lease must be taken over")
	}
	done()
}

func TestLeaseRoles(t *testing.T) {
	l := NewLeaser(func() dbx.Builder { return nil }, RoleAPI, nil)
	if run, _ := l.Guard("anything", time.Now()); run {
		t.Fatal("role api must not run crons")
	}
	if run, _ := l.Guard("__pbRateLimitersCleanup__", time.Now()); !run {
		t.Fatal("process-local jobs run on every replica")
	}
}

func TestParseRole(t *testing.T) {
	for in, want := range map[string]Role{"": RoleAll, "all": RoleAll, "api": RoleAPI, "worker": RoleWorker, "WORKER": RoleWorker} {
		got, err := ParseRole(in)
		if err != nil || got != want {
			t.Errorf("ParseRole(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseRole("primary"); err == nil {
		t.Error("unknown role must fail")
	}
}

func TestIsMigrateRun(t *testing.T) {
	cases := map[string]bool{"migrate": true, "migrate up": true, "migrate down": false, "migrate create x": false, "serve": false}
	for in, want := range cases {
		if got := IsMigrateRun(strings.Fields(in)); got != want {
			t.Errorf("%q: got %v want %v", in, got, want)
		}
	}
}

func TestWorkerServesOnlyHealthAndMetrics(t *testing.T) {
	for p, want := range map[string]bool{"/livez": true, "/readyz": true, "/api/health": true, "/metrics": true, "/api/collections": false, "/_/": false} {
		if got := workerAllowed(p); got != want {
			t.Errorf("%s: got %v want %v", p, got, want)
		}
	}
}
