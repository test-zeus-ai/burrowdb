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

// Leaser makes each cron job fire once per tick across all replicas.
//
// A replica claims a job's slot (the minute the tick is for) with one INSERT ... ON CONFLICT DO
// UPDATE that only succeeds when the stored slot is older and no other replica holds the job. The
// claim is a row, not a session lock, so it works through a transaction pooler and survives a
// failover. Times are unix milliseconds.
type Leaser struct {
	db     func() dbx.Builder
	holder string
	ttl    time.Duration
	role   Role
	log    *slog.Logger

	ran, skipped, failed atomic.Int64
	mu                   sync.Mutex
	running              map[string]bool
}

// NewLeaser builds a leaser for this process.
func NewLeaser(db func() dbx.Builder, role Role, log *slog.Logger) *Leaser {
	host, _ := os.Hostname()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	if log == nil {
		log = slog.Default()
	}
	return &Leaser{
		db:      db,
		holder:  host + "-" + hex.EncodeToString(b),
		ttl:     DefaultLeaseTTL,
		role:    role,
		log:     log,
		running: map[string]bool{},
	}
}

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
	l.ran.Add(1)

	ctx, cancel := context.WithCancel(context.Background())
	go l.heartbeat(ctx, jobID)
	return true, func() {
		cancel()
		l.release(jobID)
		unmark()
	}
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

// heartbeat extends the lease while the job runs. There is no fencing: a holder whose heartbeats keep failing for
// longer than the TTL keeps running its job while another replica may claim the next slot. Jobs that must never
// overlap need their own guard (for example an advisory lock inside the job).
func (l *Leaser) heartbeat(ctx context.Context, jobID string) {
	t := time.NewTicker(l.ttl / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, err := l.db().NewQuery(`UPDATE "` + LeaseTable + `" SET "expiresAt" = ` + dbNowMillis + ` + {:ttl} WHERE "job" = {:job} AND "holder" = {:holder}`).
				Bind(dbx.Params{"ttl": l.ttl.Milliseconds(), "job": jobID, "holder": l.holder}).Execute()
			if err != nil {
				l.log.Warn("cron lease heartbeat failed", "job", jobID, "error", err)
			}
		}
	}
}

func (l *Leaser) release(jobID string) {
	_, err := l.db().NewQuery(`UPDATE "` + LeaseTable + `" SET "expiresAt" = 0 WHERE "job" = {:job} AND "holder" = {:holder}`).
		Bind(dbx.Params{"job": jobID, "holder": l.holder}).Execute()
	if err != nil {
		l.log.Warn("cron lease release failed", "job", jobID, "error", err)
	}
}

// InstallLeases puts the leaser in front of the app's scheduler. Call it from OnBootstrap after Next.
func InstallLeases(app core.App, l *Leaser) error {
	if err := EnsureTable(app.NonconcurrentDB()); err != nil {
		return err
	}
	app.Cron().SetGuard(l.Guard)
	return nil
}
