package server

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// DefaultDrainFile is the file a preStop hook creates to take a replica out of the load balancer.
const DefaultDrainFile = "/tmp/burrow-drain"

// Health answers /livez and /readyz.
type Health struct {
	app       core.App
	role      Role
	drainFile string
	draining  atomic.Bool
	migrated  atomic.Bool
}

// NewHealth builds the health checker for app.
func NewHealth(app core.App, role Role) *Health {
	f := os.Getenv("BURROW_DRAIN_FILE")
	if f == "" {
		f = DefaultDrainFile
	}
	return &Health{app: app, role: role, drainFile: f}
}

// StartDraining marks the replica not ready (used on SIGTERM as well as via the drain file).
func (h *Health) StartDraining() { h.draining.Store(true) }

// Ready reports whether this replica should receive traffic, and why not.
func (h *Health) Ready(ctx context.Context) (bool, string) {
	if h.draining.Load() {
		return false, "draining"
	}
	if _, err := os.Stat(h.drainFile); err == nil {
		return false, "draining"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var one int
	if err := h.app.ConcurrentDB().NewQuery("SELECT 1").WithContext(ctx).Row(&one); err != nil {
		return false, "database unavailable"
	}
	if !h.migrated.Load() {
		pending, err := PendingMigrations(h.app)
		if err != nil {
			return false, "cannot read migrations"
		}
		if len(pending) > 0 {
			return false, "pending migrations: " + strings.Join(pending, ", ")
		}
		h.migrated.Store(true)
	}
	return true, "ok"
}

// PendingMigrations lists registered migrations the database has not applied.
func PendingMigrations(app core.App) ([]string, error) {
	var applied []string
	if err := app.ConcurrentDB().NewQuery(`SELECT "file" FROM "` + core.DefaultMigrationsTable + `"`).Column(&applied); err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(applied))
	for _, f := range applied {
		have[f] = true
	}
	var missing []string
	for _, list := range []core.MigrationsList{core.SystemMigrations, core.AppMigrations} {
		for _, m := range list.Items() {
			if !have[m.File] {
				missing = append(missing, m.File)
			}
		}
	}
	return missing, nil
}

func (h *Health) livez(e *core.RequestEvent) error {
	return e.JSON(http.StatusOK, map[string]any{"status": "ok", "role": h.role})
}

func (h *Health) readyz(e *core.RequestEvent) error {
	ok, reason := h.Ready(e.Request.Context())
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	return e.JSON(status, map[string]any{"ready": ok, "reason": reason, "role": h.role})
}

// workerAllowed are the only paths a worker answers.
func workerAllowed(path string) bool {
	switch path {
	case "/livez", "/readyz", "/api/health", "/metrics":
		return true
	}
	return false
}
