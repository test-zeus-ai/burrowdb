// Package migrate moves a PocketBase SQLite database (pb_data/data.db) to burrowDB on PostgreSQL, and back.
//
//	schema    create the Postgres schema from the source collections (fork bootstrap + collections import, indexes deferred)
//	preflight scan the snapshot for what Postgres refuses at COPY (NUL, invalid UTF-8), the day before
//	copy      copy all tables in batches with type conversion; resumable
//	indexes   create the deferred secondary indexes, then ANALYZE
//	verify    per-table row counts and canonical checksums of the converted source vs the target (proves the load)
//	export    reverse export Postgres -> SQLite (rollback path), schema taken from a template SQLite file
//	verify-sqlite   canonical checksums of two SQLite files (round-trip proof)
//	apidiff   compare two running PocketBase APIs (SQLite-backed vs Postgres-backed) on a record sample
//	all       schema + copy + indexes + verify
//
// Nothing here writes to the SQLite source. The user guide is docs/guide/migrate-from-pocketbase.md.
package migrate

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

type options struct {
	sqlitePath string
	pgURL      string // direct (non-pooled) DSN to the server; database name is replaced per use
	dataDB     string
	batch      int
	parallel   int
	splitRows  int // tables with more rows than this are cut into key ranges (copy and full verify)
	idxWorkers int
	maintMem   string
	report     string
	strict     bool
	allowLive  bool
}

func (o *options) bind(fs *flag.FlagSet) {
	fs.StringVar(&o.sqlitePath, "sqlite", "", "source SQLite data.db (opened read-only)")
	fs.StringVar(&o.pgURL, "pg-url", "", "direct Postgres URL, not through a transaction pooler (default $BURROW_POSTGRES_DIRECT_URL, then $BURROW_POSTGRES_URL); put the password in PGPASSWORD, not here")
	fs.StringVar(&o.dataDB, "data-db", env("BURROW_DATA_DB", "burrow_data"), "target data database name")
	fs.IntVar(&o.batch, "batch", 10000, "rows per batch (one transaction each)")
	fs.IntVar(&o.parallel, "parallel", 8, "concurrent copy / check streams (key ranges of big tables count separately)")
	fs.IntVar(&o.splitRows, "split-rows", 200000, "tables above this many rows are copied and fully verified as parallel key ranges")
	fs.IntVar(&o.idxWorkers, "index-workers", 4, "concurrent CREATE INDEX sessions")
	fs.StringVar(&o.maintMem, "maintenance-mem", "1GB", "maintenance_work_mem for each index session")
	fs.StringVar(&o.report, "report", "", "write a JSON report to this path")
	fs.Bool("resume", false, "accepted for compatibility: copy always continues from its saved state (finished tables are skipped, ranges continue after the last committed key)")
	fs.BoolVar(&o.allowLive, "allow-live", false, "run even when the source has a non-empty -wal file (a running PocketBase); the copy and verify are then not a consistent snapshot")
	fs.StringVar(&emptyAutodate, "empty-autodate", "fail", "empty value in a NOT NULL date column (e.g. autodate created=''): fail | updated (use the row's updated) | epoch")
	fs.Func("json-nul", "a NUL (\\u0000 or a raw NUL byte) inside a JSON value, which jsonb cannot store: replace (write U+FFFD, count the rows and log their ids) | fail; applies to copy, verify and verify-sqlite", func(v string) error {
		if v != "replace" && v != "fail" {
			return fmt.Errorf("-json-nul must be replace or fail")
		}
		jsonNul = v
		return nil
	})
	fs.Func("fallback-time", "RFC3339 timestamp used when -empty-autodate=updated finds an empty updated too. Required then; stored with the copy state, so a resumed copy and verify use the same value", func(v string) error {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return err
		}
		fallbackTime = t.UTC().Truncate(time.Millisecond)
		return nil
	})
	fs.Func("allow-conversion", "table.column[:reason], repeatable: a conversion that replaces a value with a default or NULL and has been looked at and accepted; copy exits non-zero for any other", func(v string) error {
		allowedConversions = append(allowedConversions, v)
		return nil
	})
	fs.BoolVar(&o.strict, "strict", true, "fail on a value that cannot be converted instead of defaulting it")
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// ErrBadFlags wraps a flag parsing error.
var ErrBadFlags = errors.New("bad flags")

func flagErr(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return flag.ErrHelp
	}
	return fmt.Errorf("%w: %v", ErrBadFlags, err)
}

// ErrUsage is returned for a missing or unknown step.
var ErrUsage = fmt.Errorf("usage: %s", strings.TrimSpace(Usage))

// Run runs one step: args[0] is the step name, the rest its flags.
func Run(args []string) error {
	if len(args) < 1 {
		return ErrUsage
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	var o options
	o.bind(fs)
	// The environment fills -pg-url; the flag default stays empty so --help never prints a password.
	o.pgURL = env("BURROW_POSTGRES_DIRECT_URL", os.Getenv("BURROW_POSTGRES_URL"))
	start := time.Now()
	var err error
	// steps that read the SQLite source check that nothing is writing to it (after their flags are parsed)
	checkSource := func() error {
		if o.allowLive || o.sqlitePath == "" {
			return nil
		}
		return checkQuiescent(o.sqlitePath)
	}
	switch cmd {
	case "schema":
		var auxDB string
		var keepIdx bool
		fs.StringVar(&auxDB, "aux-db", env("BURROW_AUX_DB", "burrow_aux"), "target auxiliary (logs) database name; created empty")
		fs.BoolVar(&keepIdx, "with-indexes", false, "create the secondary indexes now instead of after the copy")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		if err := checkSource(); err != nil {
			return err
		}
		err = cmdSchema(&o, auxDB, keepIdx)
	case "copy":
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		if err := checkSource(); err != nil {
			return err
		}
		err = cmdCopy(&o)
	case "preflight":
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		if err := checkSource(); err != nil {
			return err
		}
		err = cmdPreflight(&o)
	case "indexes":
		var auxDB string
		fs.StringVar(&auxDB, "aux-db", env("BURROW_AUX_DB", "burrow_aux"), "target auxiliary database name")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		if err := checkSource(); err != nil {
			return err
		}
		err = cmdIndexes(&o, auxDB)
	case "verify":
		var fullMax int
		var samplePct int
		var orphans bool
		fs.BoolVar(&orphans, "orphans", true, "compare relation orphan counts (relations pointing at a missing record)")
		var tier string
		fs.StringVar(&tier, "tier", "window", "window: counts on everything, full checksums on small tables, a key sample on big ones, no orphan check; full: everything (background check after go-live)")
		fs.IntVar(&fullMax, "full-max-rows", 200_000, "window tier: tables above this row count are checksummed on a key sample")
		fs.IntVar(&samplePct, "sample-pct", 10, "window tier: percentage of keys sampled for tables above -full-max-rows")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		set := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if tier != "window" && tier != "full" {
			return fmt.Errorf("-tier must be window or full")
		}
		if tier == "full" {
			fullMax = int(^uint(0) >> 1)
		}
		if !set["orphans"] {
			orphans = tier == "full"
		}
		if err := checkSource(); err != nil {
			return err
		}
		err = cmdVerify(&o, fullMax, samplePct, orphans)
	case "export":
		var out, template string
		fs.StringVar(&out, "out", "", "output SQLite file (must not exist)")
		fs.StringVar(&template, "template", "", "SQLite file whose schema the export reproduces (normally the original source)")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		err = cmdExport(&o, out, template)
	case "verify-sqlite":
		var other string
		fs.StringVar(&other, "other", "", "second SQLite file to compare with -sqlite")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		err = cmdVerifySQLite(&o, other)
	case "apidiff":
		var a, b, user, pass string
		var sample, pages int
		fs.StringVar(&a, "a", "", "base URL of the SQLite-backed PocketBase")
		fs.StringVar(&b, "b", "", "base URL of the Postgres-backed PocketBase")
		fs.StringVar(&user, "user", "", "superuser email (same on both)")
		fs.StringVar(&pass, "pass", "", "superuser password (same on both); default $BURROW_PASSWORD, which keeps it out of the process list")
		fs.IntVar(&sample, "sample", 20, "records fetched by id per collection")
		fs.IntVar(&pages, "pages", 3, "random list pages compared per collection")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		if pass == "" {
			pass = os.Getenv("BURROW_PASSWORD")
		}
		err = cmdAPIDiff(&o, a, b, user, pass, sample, pages)
	case "diffcols":
		var table string
		var limit int
		fs.StringVar(&table, "table", "", "table to inspect")
		fs.IntVar(&limit, "limit", 6, "differences to print")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		err = cmdDiffCols(&o, table, limit)
	case "all":
		var auxDB, tier string
		fs.StringVar(&auxDB, "aux-db", env("BURROW_AUX_DB", "burrow_aux"), "target auxiliary database name")
		fs.StringVar(&tier, "verify-tier", "window", "verify tier: window (sampled above 200k rows, no orphan check) or full (every row and orphan counts)")
		if err := fs.Parse(args); err != nil {
			return flagErr(err)
		}
		if tier != "window" && tier != "full" {
			return fmt.Errorf("-verify-tier must be window or full")
		}
		if err := checkSource(); err != nil {
			return err
		}
		err = cmdAll(&o, auxDB, tier)
	default:
		return ErrUsage
	}
	if err != nil {
		return fmt.Errorf("%s: %w", cmd, redactErr(err, o.pgURL))
	}
	fmt.Fprintf(os.Stderr, "%s finished in %s\n", cmd, time.Since(start).Round(time.Millisecond))
	return nil
}

const Usage = `
burrow migrate-from-pocketbase <schema|preflight|copy|indexes|verify|export|verify-sqlite|apidiff|all> [flags]
  schema   -sqlite SRC -pg-url DSN -data-db NAME [-aux-db NAME] [-with-indexes]
  preflight -sqlite SRC            scan the snapshot for NUL bytes and invalid UTF-8 (the day before the window)
  copy     -sqlite SRC -pg-url DSN -data-db NAME [-batch N] [-parallel N] [-report FILE]   (re-run to continue)
  indexes  -sqlite SRC -pg-url DSN -data-db NAME
  verify   -sqlite SRC -pg-url DSN -data-db NAME [-tier window|full] [-full-max-rows N] [-sample-pct P]
  export   -pg-url DSN -data-db NAME -template SRC -out OUT.db
  verify-sqlite -sqlite A.db -other B.db -pg-url DSN -data-db NAME
  apidiff  -sqlite SRC -a URL -b URL -user EMAIL [-sample N] [-pages N]   (password in BURROW_PASSWORD)
  all      -sqlite SRC -pg-url DSN -data-db NAME [-verify-tier window|full]
The Postgres URL can come from BURROW_POSTGRES_DIRECT_URL and its password from PGPASSWORD, which keeps both
out of the process list. Steps that read the source refuse a non-empty data.db-wal (stop PocketBase first).
`

// checkQuiescent refuses a source whose write-ahead log is not empty: a PocketBase (or a replication tool) may still
// have it open and be writing, and batches read at different moments would then not form one consistent snapshot.
// A cleanly stopped PocketBase checkpoints and empties the -wal. For a copy taken while it was running, fold the log
// into the file first (sqlite3 data.db "PRAGMA wal_checkpoint(TRUNCATE)") or make the copy with .backup.
func checkQuiescent(path string) error {
	fi, err := os.Stat(path + "-wal")
	if err == nil && fi.Size() > 0 {
		return fmt.Errorf("%s-wal is not empty (%d bytes), so something may still be writing to the source. Stop PocketBase "+
			"first; for a stopped copy, run sqlite3 %s \"PRAGMA wal_checkpoint(TRUNCATE)\" on the copy. -allow-live skips this "+
			"check (copy and verify are then not one consistent snapshot)", path, fi.Size(), path)
	}
	return nil
}
