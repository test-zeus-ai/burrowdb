package server

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
)

// Version is set at build time.
var Version = "dev"

// Cluster is what Install wires into one process.
type Cluster struct {
	Role   Role
	Leaser *Leaser
	Health *Health
}

// Install adds cron leases, health endpoints, metrics and the worker route filter to app.
func Install(app *pocketbase.PocketBase, role Role, leaseOpts ...LeaserOption) *Cluster {
	// Exclusive jobs hold their lock on the read pool: the write pool has a single connection.
	lockDB := WithLockDB(func() *sql.DB {
		if db, ok := app.ConcurrentDB().(*dbx.DB); ok {
			return db.DB()
		}
		return nil
	})
	c := &Cluster{
		Role:   role,
		Leaser: NewLeaser(func() dbx.Builder { return app.NonconcurrentDB() }, role, slog.Default(), append([]LeaserOption{lockDB}, leaseOpts...)...),
		Health: NewHealth(app, role),
	}

	app.OnBootstrap().Bind(&hook.Handler[*core.BootstrapEvent]{
		Id:       "__burrowCluster__",
		Priority: -900,
		Func: func(e *core.BootstrapEvent) error {
			if err := e.Next(); err != nil {
				return err
			}
			if err := InstallLeases(e.App, c.Leaser); err != nil {
				return fmt.Errorf("burrowDB: cron leases: %w", err)
			}
			return nil
		},
	})

	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
		Id: "__burrowServe__",
		Func: func(e *core.ServeEvent) error {
			e.Router.GET("/livez", c.Health.livez)
			e.Router.GET("/readyz", c.Health.readyz)
			e.Router.GET("/metrics", c.metrics)
			if role == RoleWorker {
				e.Router.BindFunc(func(re *core.RequestEvent) error {
					if !workerAllowed(re.Request.URL.Path) {
						return re.JSON(http.StatusNotFound, map[string]any{
							"status": 404, "message": "This replica is a burrowDB worker and does not serve the API.", "data": map[string]any{},
						})
					}
					return re.Next()
				})
			}
			if role == RoleAll {
				changed, err := ApplySettingsFromEnv(e.App)
				if err != nil {
					return fmt.Errorf("burrowDB: settings from environment: %w", err)
				}
				if len(changed) > 0 {
					e.App.Logger().Info("burrowDB: settings from environment", "changed", changed)
				}
			}
			warnClusterLayout(e.App, role)
			e.App.Logger().Info("burrowDB replica started", "role", role, "leaseHolder", c.Leaser.Holder(), "cronLeaseTTL", c.Leaser.TTL().String(), "version", Version)
			return e.Next()
		},
	})

	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		c.Health.StartDraining()
		return e.Next()
	})

	return c
}

func (c *Cluster) metrics(e *core.RequestEvent) error {
	var b strings.Builder
	ready, _ := c.Health.Ready(e.Request.Context())
	ran, skipped, failed := c.Leaser.Counts()
	fmt.Fprintf(&b, "# TYPE burrow_info gauge\nburrow_info{role=%q,version=%q} 1\n", c.Role, Version)
	fmt.Fprintf(&b, "# TYPE burrow_ready gauge\nburrow_ready %d\n", boolInt(ready))
	fmt.Fprintf(&b, "# TYPE burrow_cron_ticks_total counter\n")
	fmt.Fprintf(&b, "burrow_cron_ticks_total{outcome=\"ran\"} %d\n", ran)
	fmt.Fprintf(&b, "burrow_cron_ticks_total{outcome=\"skipped\"} %d\n", skipped)
	fmt.Fprintf(&b, "burrow_cron_ticks_total{outcome=\"error\"} %d\n", failed)
	fmt.Fprintf(&b, "# TYPE burrow_cron_lease_lost_total counter\nburrow_cron_lease_lost_total %d\n", c.Leaser.LostLeases())
	fmt.Fprintf(&b, "# TYPE burrow_realtime_clients gauge\nburrow_realtime_clients %d\n", e.App.SubscriptionsBroker().TotalClients())
	if db, ok := e.App.ConcurrentDB().(*dbx.DB); ok {
		s := db.DB().Stats()
		fmt.Fprintf(&b, "# TYPE burrow_db_connections gauge\n")
		fmt.Fprintf(&b, "burrow_db_connections{state=\"open\"} %d\nburrow_db_connections{state=\"in_use\"} %d\nburrow_db_connections{state=\"idle\"} %d\n",
			s.OpenConnections, s.InUse, s.Idle)
		fmt.Fprintf(&b, "# TYPE burrow_db_wait_total counter\nburrow_db_wait_total %d\n", s.WaitCount)
		fmt.Fprintf(&b, "# TYPE burrow_db_wait_seconds_total counter\nburrow_db_wait_seconds_total %f\n", s.WaitDuration.Seconds())
	}
	e.Response.Header().Set("Content-Type", "text/plain; version=0.0.4")
	return e.String(http.StatusOK, b.String())
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// warnClusterLayout logs the settings that only hold on a single replica: files on local disk, and LISTEN or the backup
// lock on a URL that may be a transaction-mode pooler.
func warnClusterLayout(app core.App, role Role) {
	bridge := app.IsRealtimeBridgeEnabled()
	if !app.Settings().S3.Enabled {
		switch {
		case role != RoleAll:
			app.Logger().Warn("burrowDB: files are on local disk while running as a cluster role; " +
				"enable S3-compatible storage so every replica sees the same files")
		case bridge:
			// role all with the bridge on may be one of several replicas: check once the replicas have registered
			time.AfterFunc(clusterCheckDelay, func() { warnIfSeveralReplicas(app) })
		}
	}
	if bridge && firstEnv("PB_POSTGRES_DIRECT_URL", "POSTGRES_DIRECT_URL") == "" {
		app.Logger().Warn("burrowDB: BURROW_POSTGRES_DIRECT_URL is not set, so realtime LISTEN and the backup lock use " +
			"BURROW_POSTGRES_URL; if that is a transaction-mode pooler (pgbouncer) they do not work reliably. " +
			"Set BURROW_POSTGRES_DIRECT_URL to the database itself.")
	}
}

// clusterCheckDelay is how long after start the replica count is checked.
var clusterCheckDelay = 30 * time.Second

func warnIfSeveralReplicas(app core.App) {
	var n int
	if err := app.DB().NewQuery(`SELECT count(*) FROM "_realtimeChannels"`).Row(&n); err != nil || n < 2 {
		return
	}
	app.Logger().Warn("burrowDB: several replicas share this database but files and backups are on each replica's "+
		"local disk: uploads are visible on one replica only, a backup holds only its own replica's files and a restore "+
		"replaces only the restoring replica's files. Enable S3-compatible storage.", "replicas", n)
}
