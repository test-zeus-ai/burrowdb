package server

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"
)

// MinLeaseTTL is the shortest lease BURROW_CRON_LEASE_TTL accepts. Shorter leases expire on ordinary database
// hiccups and let another worker start a job that is still running.
const MinLeaseTTL = 30 * time.Second

// LeaserOption configures a Leaser.
type LeaserOption func(*Leaser)

// WithLeaseTTL sets how long a claim lasts without a heartbeat.
func WithLeaseTTL(ttl time.Duration) LeaserOption {
	return func(l *Leaser) { l.ttl = ttl }
}

// WithExclusiveJobs marks jobs that must never overlap, even when a lease is lost. "*" marks every job.
// An exclusive job also holds a PostgreSQL advisory lock for as long as it runs.
func WithExclusiveJobs(jobs []string) LeaserOption {
	return func(l *Leaser) {
		for _, j := range jobs {
			j = strings.TrimSpace(j)
			switch j {
			case "":
			case "*":
				l.exclusiveAll = true
			default:
				l.exclusive[j] = true
			}
		}
	}
}

// WithLockDB sets the connection pool that exclusive jobs take their advisory lock from. It must not be the
// single-connection write pool: the lock keeps one connection for the whole run.
func WithLockDB(db func() *sql.DB) LeaserOption {
	return func(l *Leaser) { l.lockDB = db }
}

// LeaserOptionsFromEnv reads BURROW_CRON_LEASE_TTL (a Go duration, at least 30s) and BURROW_CRON_EXCLUSIVE (job ids
// separated by commas, or "*").
func LeaserOptionsFromEnv() ([]LeaserOption, error) {
	var opts []LeaserOption
	if v := strings.TrimSpace(os.Getenv("BURROW_CRON_LEASE_TTL")); v != "" {
		ttl, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("invalid BURROW_CRON_LEASE_TTL %q: %w", v, err)
		}
		if ttl < MinLeaseTTL {
			return nil, fmt.Errorf("invalid BURROW_CRON_LEASE_TTL %q: must be at least %s", v, MinLeaseTTL)
		}
		opts = append(opts, WithLeaseTTL(ttl))
	}
	if v := strings.TrimSpace(os.Getenv("BURROW_CRON_EXCLUSIVE")); v != "" {
		opts = append(opts, WithExclusiveJobs(strings.Split(v, ",")))
	}
	return opts, nil
}

func (l *Leaser) isExclusive(jobID string) bool {
	return l.exclusiveAll || l.exclusive[jobID]
}
