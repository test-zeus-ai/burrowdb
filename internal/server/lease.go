package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// LeaseTable holds one row per cron job: the last claimed slot and who holds the job now.
const LeaseTable = "_burrowCronLeases"

// DefaultLeaseTTL is how long a claim lasts without a heartbeat. A running job heartbeats every
// third of it, so a job that runs for hours keeps its lease; a replica that dies frees it after one TTL.
const DefaultLeaseTTL = 2 * time.Minute

// processLocalJobs clean up state that lives in each process, so every process runs them.
var processLocalJobs = map[string]bool{
	"__pbRateLimitersCleanup__": true,
}

// Leaser makes each cron job fire at most once per tick across all replicas.
//
// A replica claims a job's slot (the minute the tick is for) with one INSERT ... ON CONFLICT DO
// UPDATE that only succeeds when the stored slot is older and no other replica holds the job. The
// claim is a row, not a session lock, so it works through a transaction pooler. Times are unix
// milliseconds.
//
// A lease can be lost while its job still runs (heartbeats fail for longer than the TTL, or the row
// is taken over). The loss is logged and counted; jobs marked exclusive also hold an advisory lock,
// so the next run cannot start until the previous one ends or its database connection dies.
type Leaser struct {
	db     func() dbx.Builder
	lockDB func() *sql.DB
	holder string
	ttl    time.Duration
	role   Role
	log    *slog.Logger

	exclusive    map[string]bool
	exclusiveAll bool

	ran, skipped, failed, lost atomic.Int64
	mu                         sync.Mutex
	running                    map[string]bool
}

// leaseRun is one run of a job that won its lease.
type leaseRun struct {
	job  string
	lock *jobLock
	lost atomic.Bool
}

// NewLeaser builds a leaser for this process.
func NewLeaser(db func() dbx.Builder, role Role, log *slog.Logger, opts ...LeaserOption) *Leaser {
	host, _ := os.Hostname()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	if log == nil {
		log = slog.Default()
	}
	l := &Leaser{
		db:        db,
		holder:    host + "-" + hex.EncodeToString(b),
		ttl:       DefaultLeaseTTL,
		role:      role,
		log:       log,
		exclusive: map[string]bool{},
		running:   map[string]bool{},
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

// TTL is how long a claim lasts without a heartbeat.
func (l *Leaser) TTL() time.Duration { return l.ttl }

// LostLeases counts runs that lost their lease while the job was still running.
func (l *Leaser) LostLeases() int64 { return l.lost.Load() }

// Holder is this process's lease identity.
func (l *Leaser) Holder() string { return l.holder }

// Counts returns how many ticks this process ran, skipped and failed to decide.
func (l *Leaser) Counts() (ran, skipped, failed int64) {
	return l.ran.Load(), l.skipped.Load(), l.failed.Load()
}

// EnsureTable creates the lease table. Concurrent creation by several replicas is tolerated.
func EnsureTable(db dbx.Builder) error {
	_, err := db.NewQuery(`CREATE TABLE IF NOT EXISTS "` + LeaseTable + `" (
		"job"        TEXT PRIMARY KEY,
		"slot"       BIGINT NOT NULL DEFAULT 0,
		"holder"     TEXT NOT NULL DEFAULT '',
		"expiresAt"  BIGINT NOT NULL DEFAULT 0,
		"runs"       BIGINT NOT NULL DEFAULT 0,
		"lastRunAt"  BIGINT NOT NULL DEFAULT 0
	)`).Execute()
	if err != nil && isDuplicateObject(err) {
		return nil
	}
	return err
}

func isDuplicateObject(err error) bool {
	s := err.Error()
	return strings.Contains(s, "23505") || strings.Contains(s, "42P07") || strings.Contains(s, "already exists")
}

// Guard is the cron guard installed on the engine's scheduler.
func (l *Leaser) Guard(jobID string, tick time.Time) (bool, func()) {
	if processLocalJobs[jobID] {
		return true, nil
	}
	if !l.role.RunsCrons() {
		return false, nil
	}

	l.mu.Lock()
	if l.running[jobID] {
		l.mu.Unlock()
		l.skipped.Add(1)
		return false, nil
	}
	l.running[jobID] = true
	l.mu.Unlock()
	unmark := func() {
		l.mu.Lock()
		delete(l.running, jobID)
		l.mu.Unlock()
	}

	won, err := l.claim(jobID, tick)
	if err != nil {
		unmark()
		l.failed.Add(1)
		l.log.Warn("cron lease claim failed, skipping tick", "job", jobID, "error", err)
		return false, nil
	}
	if !won {
		unmark()
		l.skipped.Add(1)
		return false, nil
	}
	run := &leaseRun{job: jobID}
	if l.isExclusive(jobID) {
		lock, got, err := l.acquireLock(jobID)
		if err != nil || !got {
			l.release(jobID)
			unmark()
			if err != nil {
				l.failed.Add(1)
				l.log.Warn("cron lock failed, skipping tick", "job", jobID, "error", err)
			} else {
				l.skipped.Add(1)
				l.log.Warn("exclusive cron job still running elsewhere, skipping tick", "job", jobID)
			}
			return false, nil
		}
		run.lock = lock
	}
	l.ran.Add(1)

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.heartbeat(ctx, run)
	}()
	return true, func() {
		cancel()
		<-stopped
		if !l.release(jobID) {
			l.markLost(run, "another process held the lease when the job finished")
		}
		if run.lock != nil {
			run.lock.close()
		}
		unmark()
	}
}

// markLost records, once per run, that the job kept running without its lease.
func (l *Leaser) markLost(run *leaseRun, reason string) {
	if !run.lost.CompareAndSwap(false, true) {
		return
	}
	l.lost.Add(1)
	msg := "cron lease lost while the job was running; another process may run the job at the same time"
	if run.lock != nil {
		msg = "cron lease lost while the job was running; its advisory lock still keeps other runs out"
	}
	l.log.Error(msg, "job", run.job, "holder", l.holder, "reason", reason)
}

// dbNowMillis is the database server's clock in Unix milliseconds. Lease times are compared on one clock (the
// database's), so a replica whose clock is off by more than the TTL cannot take a live lease.
const dbNowMillis = `(extract(epoch from clock_timestamp()) * 1000)::bigint`

func (l *Leaser) claim(jobID string, tick time.Time) (bool, error) {
	slot := tick.Truncate(time.Minute).UnixMilli()
	var holder string
	err := l.db().NewQuery(`INSERT INTO "` + LeaseTable + `" ("job","slot","holder","expiresAt","runs","lastRunAt")
		VALUES ({:job},{:slot},{:holder},` + dbNowMillis + ` + {:ttl},1,` + dbNowMillis + `)
		ON CONFLICT ("job") DO UPDATE SET
			"slot" = EXCLUDED."slot", "holder" = EXCLUDED."holder", "expiresAt" = EXCLUDED."expiresAt",
			"runs" = "` + LeaseTable + `"."runs" + 1, "lastRunAt" = EXCLUDED."lastRunAt"
		WHERE "` + LeaseTable + `"."slot" < EXCLUDED."slot" AND "` + LeaseTable + `"."expiresAt" < ` + dbNowMillis + `
		RETURNING "holder"`).
		Bind(dbx.Params{"job": jobID, "slot": slot, "holder": l.holder, "ttl": l.ttl.Milliseconds()}).
		Row(&holder)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || strings.Contains(err.Error(), "no rows") {
			return false, nil
		}
		return false, err
	}
	return holder == l.holder, nil
}

// heartbeat extends the lease while the job runs, and keeps an exclusive job's lock transaction alive. A cron job
// cannot be cancelled, so a lost lease is reported, not enforced: the job runs to the end.
func (l *Leaser) heartbeat(ctx context.Context, run *leaseRun) {
	every := l.ttl / 3
	if run.lock != nil && every > lockPingInterval {
		every = lockPingInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	renewed := time.Now()
	takenOver := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if run.lock != nil {
			if err := run.lock.ping(); err != nil {
				l.log.Warn("cron lock connection failed", "job", run.job, "error", err)
			}
		}
		if takenOver {
			continue
		}
		// After failed renewals, keep trying: while the row is still ours, renewing it keeps other workers out.
		res, err := l.db().NewQuery(`UPDATE "` + LeaseTable + `" SET "expiresAt" = ` + dbNowMillis + ` + {:ttl} WHERE "job" = {:job} AND "holder" = {:holder}`).
			Bind(dbx.Params{"ttl": l.ttl.Milliseconds(), "job": run.job, "holder": l.holder}).Execute()
		if err != nil {
			l.log.Warn("cron lease heartbeat failed", "job", run.job, "error", err)
			if time.Since(renewed) > l.ttl {
				l.markLost(run, "heartbeats failed for longer than the lease TTL")
			}
			continue
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			takenOver = true
			l.markLost(run, "another process took the lease")
			continue
		}
		renewed = time.Now()
	}
}

// release frees the lease for the next tick. It reports whether this process still held it; an error counts as held.
func (l *Leaser) release(jobID string) bool {
	res, err := l.db().NewQuery(`UPDATE "` + LeaseTable + `" SET "expiresAt" = 0 WHERE "job" = {:job} AND "holder" = {:holder}`).
		Bind(dbx.Params{"job": jobID, "holder": l.holder}).Execute()
	if err != nil {
		l.log.Warn("cron lease release failed", "job", jobID, "error", err)
		return true
	}
	n, err := res.RowsAffected()
	return err != nil || n > 0
}

// InstallLeases puts the leaser in front of the app's scheduler. Call it from OnBootstrap after Next.
func InstallLeases(app core.App, l *Leaser) error {
	if err := EnsureTable(app.NonconcurrentDB()); err != nil {
		return err
	}
	app.Cron().SetGuard(l.Guard)
	return nil
}
