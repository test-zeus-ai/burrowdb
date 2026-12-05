package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// lockNamespace is the first key of every cron advisory lock ("burr"), so they cannot collide with locks an app takes.
const lockNamespace int32 = 0x62757272

// lockPingInterval keeps the lock's transaction busy well inside idle_in_transaction_session_timeout (60s in the
// shipped deployments), whatever the lease TTL.
const lockPingInterval = 20 * time.Second

const lockTimeout = 10 * time.Second

// jobLock is a transaction-scoped advisory lock held on its own connection for one run of an exclusive job.
// PostgreSQL holds it until the transaction ends or the connection dies, so a frozen or slow worker keeps it
// even after its lease row expires. A transaction keeps one server connection in pgbouncer's transaction mode.
type jobLock struct {
	conn *sql.Conn
	tx   *sql.Tx
}

// acquireLock tries to take the job's lock. It returns got=false when another run holds it.
func (l *Leaser) acquireLock(jobID string) (*jobLock, bool, error) {
	if l.lockDB == nil {
		return nil, false, errors.New("no connection pool for exclusive cron locks")
	}
	db := l.lockDB()
	if db == nil {
		return nil, false, errors.New("no connection pool for exclusive cron locks")
	}
	ctx, cancel := context.WithTimeout(context.Background(), lockTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("connect for cron lock: %w", err)
	}
	// The transaction outlives ctx; database/sql would roll it back when its context ends.
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		conn.Close()
		return nil, false, fmt.Errorf("begin cron lock transaction: %w", err)
	}
	var got bool
	err = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1, hashtext($2))`, lockNamespace, "burrow_cron:"+jobID).Scan(&got)
	lk := &jobLock{conn: conn, tx: tx}
	if err != nil || !got {
		lk.close()
		if err != nil {
			return nil, false, fmt.Errorf("take cron lock: %w", err)
		}
		return nil, false, nil
	}
	return lk, true, nil
}

func (lk *jobLock) ping() error {
	ctx, cancel := context.WithTimeout(context.Background(), lockTimeout)
	defer cancel()
	_, err := lk.tx.ExecContext(ctx, `SELECT 1`)
	return err
}

func (lk *jobLock) close() {
	_ = lk.tx.Rollback()
	_ = lk.conn.Close()
}
