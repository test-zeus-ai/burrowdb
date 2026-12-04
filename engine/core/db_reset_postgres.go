package core

import "github.com/pocketbase/dbx"

// ResetIdleDBConnections closes the idle connections of the data database pools (burrowDB).
//
// Each connection caches the description of the statements it ran. After a column is added or removed, the
// next run of such a statement on an old connection fails once (dbx retries it outside a transaction). Closing
// the idle connections when a collection changes means the next requests open fresh ones that describe the new
// shape, so a transaction is not the first to find out. Connections in use are left alone.
func (app *BaseApp) ResetIdleDBConnections() {
	reset := func(b dbx.Builder, keep int) {
		if db, ok := b.(*dbx.DB); ok {
			db.DB().SetMaxIdleConns(0)
			db.DB().SetMaxIdleConns(keep)
		}
	}
	reset(app.concurrentDB, app.config.DataMaxIdleConns)
	reset(app.nonconcurrentDB, 1)
}
