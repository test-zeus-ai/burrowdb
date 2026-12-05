package server

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pocketbase/pocketbase/core"
)

// migrateLockKey identifies the migrate step's advisory lock (keyed further by the data database).
const migrateLockKey = 0x6d696772 // "migr"

// IsMigrateRun reports whether this process was started to apply migrations (`burrow migrate` or `migrate up`).
func IsMigrateRun(args []string) bool {
	if len(args) == 0 || args[0] != "migrate" {
		return false
	}
	return len(args) == 1 || args[1] == "up"
}

// ConfigureMigrations decides whether this process applies migrations, and prepares the environment.
//
//   - `burrow migrate` applies them on the direct connection with describe_exec, without the realtime bridge;
//   - role all applies them at start, as PocketBase always has;
//   - roles api and worker leave them to the migrate step unless BURROW_RUN_MIGRATIONS=true, and stay
//     not ready (see /readyz) while a registered migration is pending.
func ConfigureMigrations(role Role, args []string) (bool, error) {
	if IsMigrateRun(args) {
		direct := firstEnv("POSTGRES_DIRECT_URL", "POSTGRES_URL")
		if direct == "" {
			return false, fmt.Errorf("burrow migrate needs BURROW_POSTGRES_DIRECT_URL (or BURROW_POSTGRES_URL)")
		}
		u, err := url.Parse(direct)
		if err != nil {
			return false, fmt.Errorf("invalid postgres url: %w", core.RedactDBError(err))
		}
		q := u.Query()
		q.Set("default_query_exec_mode", "describe_exec")
		u.RawQuery = q.Encode()
		os.Setenv("POSTGRES_URL", u.String())
		os.Setenv("PB_POSTGRES_URL", u.String())
		os.Setenv("PB_REALTIME_BRIDGE", "false")
		os.Setenv("PB_RUN_SYSTEM_MIGRATIONS", "true")
		return true, nil
	}
	run, err := boolEnv("BURROW_RUN_MIGRATIONS", role == RoleAll)
	if err != nil {
		return false, err
	}
	if _, set := os.LookupEnv("PB_RUN_SYSTEM_MIGRATIONS"); !set {
		os.Setenv("PB_RUN_SYSTEM_MIGRATIONS", fmt.Sprint(run))
	}
	return run, nil
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// AcquireMigrateLock takes the cluster-wide migrate lock on a direct connection and returns its release.
// A second migrate step waits (up to the timeout) rather than running the same migrations twice.
func AcquireMigrateLock(ctx context.Context, timeout time.Duration) (func(), error) {
	direct := firstEnv("POSTGRES_DIRECT_URL", "POSTGRES_URL")
	u, err := url.Parse(direct)
	if err != nil {
		return nil, fmt.Errorf("migrate lock: invalid postgres url: %w", core.RedactDBError(err))
	}
	u.Path = "/postgres"
	q := u.Query()
	q.Del("default_query_exec_mode")
	u.RawQuery = q.Encode()
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate lock: %w", core.RedactDBError(err))
	}
	key := os.Getenv("POSTGRES_DATA_DB")
	deadline := time.Now().Add(timeout)
	for {
		var ok bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1, hashtext($2))`, migrateLockKey, key).Scan(&ok); err != nil {
			conn.Close()
			db.Close()
			return nil, fmt.Errorf("migrate lock: %w", core.RedactDBError(err))
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			conn.Close()
			db.Close()
			return nil, fmt.Errorf("another migrate step holds the lock for %q", key)
		}
		time.Sleep(time.Second)
	}
	return func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1, hashtext($2))`, migrateLockKey, key)
		conn.Close()
		db.Close()
	}, nil
}

// ReconnectPoolers asks each pgbouncer (BURROW_PGBOUNCER_ADMIN_URLS, comma separated, database
// "pgbouncer") to replace its server connections, so no pooled connection keeps a statement prepared
// against the old table shapes.
func ReconnectPoolers(ctx context.Context) []error {
	var errs []error
	for _, raw := range strings.Split(os.Getenv("BURROW_PGBOUNCER_ADMIN_URLS"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			errs = append(errs, core.RedactDBError(err))
			continue
		}
		q := u.Query()
		q.Set("default_query_exec_mode", "simple_protocol")
		u.RawQuery = q.Encode()
		db, err := sql.Open("pgx", u.String())
		if err != nil {
			errs = append(errs, core.RedactDBError(err))
			continue
		}
		if _, err := db.ExecContext(ctx, "RECONNECT"); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", u.Host, core.RedactDBError(err)))
		}
		db.Close()
	}
	return errs
}

// appliedMigrations counts the data database's applied migrations on the direct connection (-1 when unknown,
// e.g. before the first migration created the table).
func appliedMigrations() int {
	direct := firstEnv("POSTGRES_DIRECT_URL", "POSTGRES_URL")
	u, err := url.Parse(direct)
	if err != nil || direct == "" {
		return -1
	}
	u.Path = "/" + os.Getenv("POSTGRES_DATA_DB")
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		return -1
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n := -1
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM "_migrations"`).Scan(&n); err != nil {
		return -1
	}
	return n
}
