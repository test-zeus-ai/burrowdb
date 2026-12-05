package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/plugins/jsvm"
	"github.com/pocketbase/pocketbase/plugins/migratecmd"
)

// RunEngine runs an engine command (serve, migrate, superuser, ...) with burrowDB's cluster wiring.
// args are the command line after the binary name.
func RunEngine(args []string) error {
	ApplyEnv()
	role, err := RoleFromEnv()
	if err != nil {
		return err
	}
	migrating := IsMigrateRun(args)
	if _, err := ConfigureMigrations(role, args); err != nil {
		return err
	}
	if migrating {
		release, err := AcquireMigrateLock(context.Background(), 10*time.Minute)
		if err != nil {
			return err
		}
		defer release()
	}

	os.Args = append([]string{os.Args[0]}, args...)
	app := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultEncryptionEnv: EncryptionEnv,
	})

	hooksDir := envOr("BURROW_HOOKS_DIR", filepath.Join(app.DataDir(), "../pb_hooks"))
	migrationsDir := envOr("BURROW_MIGRATIONS_DIR", filepath.Join(app.DataDir(), "../pb_migrations"))
	jsvm.MustRegister(app, jsvm.Config{HooksDir: hooksDir, MigrationsDir: migrationsDir})
	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		TemplateLang: migratecmd.TemplateLangJS,
		Dir:          migrationsDir,
		Automigrate:  os.Getenv("BURROW_AUTOMIGRATE") == "true",
	})

	leaseOpts, err := LeaserOptionsFromEnv()
	if err != nil {
		return err
	}
	Install(app, role, leaseOpts...)
	if migrating {
		// The migrate step is the one process that writes settings and the first superuser from the
		// environment; it runs once per deploy, before any replica serves.
		app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
			changed, err := ApplySettingsFromEnv(e.App)
			if len(changed) > 0 {
				fmt.Fprintln(os.Stderr, "settings from environment:", strings.Join(changed, ", "))
			}
			return errors.Join(err, e.Next())
		})
	}

	before := -1
	if migrating {
		before = appliedMigrations()
	}
	if err := app.Start(); err != nil {
		return err
	}
	// Pooled server connections keep statements described against the old tables: have pgbouncer replace them,
	// but only when this step changed something (every pod runs the step as an init container).
	if migrating && appliedMigrations() != before {
		for _, err := range ReconnectPoolers(context.Background()) {
			fmt.Fprintln(os.Stderr, "warning: pgbouncer RECONNECT:", err)
		}
	}
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
