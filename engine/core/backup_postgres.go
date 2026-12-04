package core

// burrowDB: backups and restores on PostgreSQL.
//
// A backup is the same zip the Backups API has always produced, so the dashboard, the API, the
// scheduled backups and the S3 backup storage keep working. Inside it, the SQLite files are replaced by
// two pg_dump archives (custom format) and a manifest:
//
//	burrow_backup.json   format, database names, creation time
//	data.pgdump          pg_dump --format=custom of the data database
//	auxiliary.pgdump     pg_dump --format=custom of the logs database
//	storage/...          local uploaded files, when files are not on S3
//
// pg_dump and pg_restore run as child processes and stream through stdout and stdin, so no dump is
// staged on the replica's disk. BURROW_PG_DUMP and BURROW_PG_RESTORE replace the command (for example
// a wrapper that runs the tools in a container); the default is pg_dump and pg_restore from PATH.
//
// A restore loads each archive into a new database, then swaps names: the live database stops taking
// connections, its sessions are ended, it is renamed to <name>_pre_restore_<time> and the restored one
// takes its name. Every replica's pool reconnects to the restored database by name, and all replicas
// reload their collection and settings caches. The previous database is kept for inspection unless
// BURROW_RESTORE_DROP_PREVIOUS=true.

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/pocketbase/pocketbase/tools/store"
)

const (
	pgBackupManifest = "burrow_backup.json"
	pgDataDump       = "data.pgdump"
	pgAuxDump        = "auxiliary.pgdump"
	pgBackupFormat   = "burrowdb-postgres/1"

	// backupLockKey is the advisory lock id that serialises backups and restores across replicas.
	backupLockKey = 0x62757272 // "burr" (the two-key form takes int4)
)

type pgBackupInfo struct {
	Format    string `json:"format"`
	DataDB    string `json:"dataDB"`
	AuxDB     string `json:"auxDB"`
	CreatedAt string `json:"createdAt"`
}

// IsPostgres reports whether the app stores its data in PostgreSQL.
func (app *BaseApp) IsPostgres() bool {
	return app.config.PostgresURL != ""
}

// PostgresAdminURL returns the direct (non-pooled) connection URL for dbName, for tools and
// statements that cannot run through a transaction pooler.
func (app *BaseApp) PostgresAdminURL(dbName string) (string, error) {
	raw := app.config.PostgresDirectURL
	if raw == "" {
		raw = app.config.PostgresURL
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid postgres url: %w", err)
	}
	u.Path = "/" + dbName
	q := u.Query()
	// pgx-only parameters that libpq tools refuse
	for _, k := range []string{"default_query_exec_mode", "statement_cache_capacity", "description_cache_capacity", "pool_max_conns"} {
		q.Del(k)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func pgToolCommand(ctx context.Context, envKey, def string, args ...string) *exec.Cmd {
	parts := strings.Fields(os.Getenv(envKey))
	if len(parts) == 0 {
		parts = []string{def}
	}
	return exec.CommandContext(ctx, parts[0], append(parts[1:], args...)...)
}

// withClusterBackupLock runs fn while holding a session advisory lock on a direct connection, so only
// one backup or restore runs in the whole cluster at a time.
func (app *BaseApp) withClusterBackupLock(ctx context.Context, fn func() error) error {
	// the lock lives in the maintenance database (a restore ends every session on the install's own databases)
	// and is keyed by the data database name, so separate installs on one server do not block each other
	adminURL, err := app.PostgresAdminURL("postgres")
	if err != nil {
		return err
	}
	db, err := sql.Open("pgx", adminURL)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("backup lock: %w", err)
	}
	defer conn.Close()
	var ok bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1, hashtext($2))`, backupLockKey, app.PostgresDataDB()).Scan(&ok); err != nil {
		return fmt.Errorf("backup lock: %w", err)
	}
	if !ok {
		return errors.New("try again later - another backup/restore operation is running in the cluster")
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1, hashtext($2))`, backupLockKey, app.PostgresDataDB())
	return fn()
}

func (app *BaseApp) pgDumpToZip(ctx context.Context, z *zipWriter, dbName, entry string) error {
	dbURL, err := app.PostgresAdminURL(dbName)
	if err != nil {
		return err
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	w, err := z.w.CreateHeader(&zip.FileHeader{Name: entry, Method: zip.Store, Modified: time.Now()})
	if err != nil {
		return err
	}
	cmd := pgToolCommand(ctx, "BURROW_PG_DUMP", "pg_dump",
		"--format=custom", "--compress=6", "--no-owner", "--no-privileges", "--dbname="+dbURL)
	var stderr strings.Builder
	cmd.Stdout = w
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_dump %s: %w: %s", dbName, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func createPostgresZip(be *BackupEvent, app *BaseApp, tempZipPath string) error {
	if err := os.MkdirAll(filepath.Dir(tempZipPath), os.ModePerm); err != nil {
		return err
	}
	zipper, err := newZipWriter(tempZipPath)
	if err != nil {
		return err
	}
	defer zipper.close()

	ctx := be.Context
	if ctx == nil {
		ctx = context.Background()
	}

	info, _ := json.MarshalIndent(pgBackupInfo{
		Format:    pgBackupFormat,
		DataDB:    app.PostgresDataDB(),
		AuxDB:     app.PostgresAuxDB(),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	zipper.mu.Lock()
	mw, err := zipper.w.Create(pgBackupManifest)
	if err == nil {
		_, err = mw.Write(info)
	}
	zipper.mu.Unlock()
	if err != nil {
		return err
	}

	if err := app.pgDumpToZip(ctx, zipper, app.PostgresDataDB(), pgDataDump); err != nil {
		return err
	}
	if err := app.pgDumpToZip(ctx, zipper, app.PostgresAuxDB(), pgAuxDump); err != nil {
		return err
	}

	// the rest of pb_data (local storage files, when files are not on S3)
	excluded := store.New[string, struct{}](nil)
	// SQLite files left in pb_data (for example from before a migration) are not part of a PostgreSQL backup
	for _, name := range []string{dataDBFilename, dataDBFilename + "-wal", dataDBFilename + "-shm",
		auxDBFilename, auxDBFilename + "-wal", auxDBFilename + "-shm"} {
		excluded.Set(normalizePathExclude(name), struct{}{})
	}
	for _, name := range be.Exclude {
		excluded.Set(normalizePathExclude(name), struct{}{})
	}
	if err := zipper.copyDirToZip(os.DirFS(app.DataDir()), excluded); err != nil {
		return err
	}

	return zipper.close()
}

// isPostgresBackup reports whether an extracted backup dir holds pg_dump archives.
func isPostgresBackup(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, pgDataDump))
	return err == nil
}

func (app *BaseApp) restorePostgresDatabase(ctx context.Context, dbName, dumpPath string) error {
	adminURL, err := app.PostgresAdminURL("postgres")
	if err != nil {
		return err
	}
	admin, err := sql.Open("pgx", adminURL)
	if err != nil {
		return err
	}
	defer admin.Close()

	stamp := time.Now().UTC().Format("20060102150405")
	tmpName := dbName + "_restoring_" + strings.ToLower(security.PseudorandomString(4))
	prevName := dbName + "_pre_restore_" + stamp

	if _, err := admin.ExecContext(ctx, fmt.Sprintf(
		`CREATE DATABASE %q ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`, tmpName)); err != nil {
		return fmt.Errorf("create %s: %w", tmpName, err)
	}
	dropTmp := true
	defer func() {
		if dropTmp {
			_, _ = admin.ExecContext(context.Background(), fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, tmpName))
		}
	}()

	tmpURL, err := app.PostgresAdminURL(tmpName)
	if err != nil {
		return err
	}
	f, err := os.Open(dumpPath)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := pgToolCommand(ctx, "BURROW_PG_RESTORE", "pg_restore",
		"--no-owner", "--no-privileges", "--exit-on-error", "--dbname="+tmpURL)
	var stderr strings.Builder
	cmd.Stdin = f
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_restore %s: %w: %s", dbName, err, strings.TrimSpace(stderr.String()))
	}

	// swap names: nothing may connect to the live database between the end of its sessions and the rename
	stmts := []string{
		fmt.Sprintf(`ALTER DATABASE %q ALLOW_CONNECTIONS false`, dbName),
		fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%s' AND pid <> pg_backend_pid()`, dbName),
		fmt.Sprintf(`ALTER DATABASE %q RENAME TO %q`, dbName, prevName),
		fmt.Sprintf(`ALTER DATABASE %q RENAME TO %q`, tmpName, dbName),
		fmt.Sprintf(`ALTER DATABASE %q ALLOW_CONNECTIONS true`, prevName),
	}
	for i, st := range stmts {
		var execErr error
		for attempt := 0; attempt < 20; attempt++ {
			if _, execErr = admin.ExecContext(ctx, st); execErr == nil {
				break
			}
			// a session that raced the terminate: end it again and retry the rename
			if i == 2 {
				_, _ = admin.ExecContext(ctx, stmts[1])
			}
			time.Sleep(100 * time.Millisecond)
		}
		if execErr != nil {
			if i >= 1 {
				_, _ = admin.ExecContext(context.Background(), fmt.Sprintf(`ALTER DATABASE %q ALLOW_CONNECTIONS true`, dbName))
			}
			return fmt.Errorf("swap %s: %w", dbName, execErr)
		}
	}
	dropTmp = false

	if os.Getenv("BURROW_RESTORE_DROP_PREVIOUS") == "true" {
		_, _ = admin.ExecContext(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, prevName))
	} else {
		app.Logger().Info("restore kept the previous database", "database", prevName)
	}
	return nil
}

// restorePostgresBackup loads the archives of an extracted backup and swaps them in.
func (app *BaseApp) restorePostgresBackup(ctx context.Context, extractedDir string) error {
	if raw, err := os.ReadFile(filepath.Join(extractedDir, pgBackupManifest)); err == nil {
		var info pgBackupInfo
		if json.Unmarshal(raw, &info) == nil && info.Format != pgBackupFormat {
			return fmt.Errorf("unsupported backup format %q", info.Format)
		}
	}
	// logs first: a failure there leaves the data untouched
	if _, err := os.Stat(filepath.Join(extractedDir, pgAuxDump)); err == nil {
		if err := app.restorePostgresDatabase(ctx, app.PostgresAuxDB(), filepath.Join(extractedDir, pgAuxDump)); err != nil {
			return err
		}
	}
	if err := app.restorePostgresDatabase(ctx, app.PostgresDataDB(), filepath.Join(extractedDir, pgDataDump)); err != nil {
		return err
	}
	for _, f := range []string{pgBackupManifest, pgDataDump, pgAuxDump} {
		_ = os.Remove(filepath.Join(extractedDir, f))
	}
	return nil
}

// reloadAfterPostgresRestore refreshes this replica's caches and asks every other replica to do the same.
func (app *BaseApp) reloadAfterPostgresRestore() error {
	var lastErr error
	for attempt := 0; attempt < 20; attempt++ {
		if lastErr = app.ReloadSettings(); lastErr == nil {
			if lastErr = app.ReloadCachedCollections(); lastErr == nil {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if lastErr != nil {
		return lastErr
	}
	if app.IsRealtimeBridgeEnabled() {
		for _, kind := range []string{"collection_updated", "settings_updated"} {
			_, _ = app.NonconcurrentDB().NewQuery(`SELECT pg_notify('shared_bridge_channel', {:msg})`).
				Bind(map[string]any{"msg": kind + "|empty-payload"}).Execute()
		}
	}
	return nil
}
