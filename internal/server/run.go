package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pocketbase/pocketbase"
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

	Install(app, role)

	if err := app.Start(); err != nil {
		return err
	}
	if migrating {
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
