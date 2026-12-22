package core

import (
	"context"
	"database/sql/driver"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pocketbase/dbx"
)

// burrowDB: the data pool's idle limit, kept in the app store so ResetIdleDBConnections can put it back through any
// App (the *pocketbase.PocketBase wrapper embeds the App interface, so BaseApp-only methods are not reachable on it).
const dataMaxIdleConnsStoreKey = "@burrowDataMaxIdleConns"

// IsPostgresApp reports whether app stores its data in PostgreSQL. Unlike (*BaseApp).IsPostgres it works on any App,
// wrappers included.
func IsPostgresApp(app App) bool {
	if app == nil {
		return false
	}
	db, ok := app.ConcurrentDB().(*dbx.DB)
	return ok && db.DriverName() == "pgx"
}

// ResetIdleDBConnections closes the idle connections of the data database pools (burrowDB).
//
// Each connection caches the description of the statements it ran. After a column is added or removed, the
// next run of such a statement on an old connection fails once (dbx retries it outside a transaction). Closing
// the idle connections when a collection changes means the next requests open fresh ones that describe the new
// shape, so a transaction is not the first to find out. A connection in use finishes its work and
// forgets its statements before its next use (see openPostgres).
func (app *BaseApp) ResetIdleDBConnections() {
	ResetIdleDBConnections(app)
}

// ResetIdleDBConnections is (*BaseApp).ResetIdleDBConnections for any App. The idle limit is restored to the
// configured value; on PostgreSQL the concurrent and nonconcurrent pools are one pool and are reset once.
func ResetIdleDBConnections(app App) {
	if app == nil {
		return
	}
	schemaGeneration.Add(1)
	keep, _ := app.Store().Get(dataMaxIdleConnsStoreKey).(int)
	reset := func(b dbx.Builder, keep int) {
		if db, ok := b.(*dbx.DB); ok {
			db.DB().SetMaxIdleConns(0)
			db.DB().SetMaxIdleConns(keep)
		}
	}
	concurrent, nonconcurrent := app.ConcurrentDB(), app.NonconcurrentDB()
	reset(concurrent, keep)
	if c, ok := concurrent.(*dbx.DB); ok {
		if n, ok := nonconcurrent.(*dbx.DB); ok && n == c {
			return
		}
	}
	reset(nonconcurrent, 1)
}

// schemaGeneration counts the collection changes this process knows of (burrowDB).
var schemaGeneration atomic.Uint64

const schemaGenerationKey = "burrow_schema_generation"

// openPostgres opens a pool whose connections forget their statements after a collection change: they may hold
// descriptions of the old table shape, and SetMaxIdleConns reaches only the ones that are idle at that moment (burrowDB).
func openPostgres(dsn string) (*dbx.DB, error) {
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}

	db := stdlib.OpenDB(*config,
		stdlib.OptionAfterConnect(func(_ context.Context, conn *pgx.Conn) error {
			conn.PgConn().CustomData()[schemaGenerationKey] = schemaGeneration.Load()
			return nil
		}),
		stdlib.OptionResetSession(func(ctx context.Context, conn *pgx.Conn) error {
			current := schemaGeneration.Load()
			if conn.PgConn().CustomData()[schemaGenerationKey] == current {
				return nil
			}
			// Not simply ErrBadConn: database/sql takes three connections at most, and when all are in use a waiting
			// request can get three old ones and fail.
			if err := conn.DeallocateAll(ctx); err != nil {
				return driver.ErrBadConn
			}
			conn.PgConn().CustomData()[schemaGenerationKey] = current
			return nil
		}),
	)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}

	return dbx.NewFromDB(db, "pgx"), nil
}
