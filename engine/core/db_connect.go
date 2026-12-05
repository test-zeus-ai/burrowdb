//go:build !no_default_driver

package core

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pocketbase/dbx"
	_ "modernc.org/sqlite"
)

func DefaultDBConnect(dbPath string) (*dbx.DB, error) {
	// Note: the busy_timeout pragma must be first because
	// the connection needs to be set to block on busy before WAL mode
	// is set in case it hasn't been already set by another connection.
	pragmas := "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=journal_size_limit(200000000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-32000)&_defensive=1"

	db, err := dbx.Open("sqlite", dbPath+pragmas)
	if err != nil {
		return nil, err
	}

	return db, nil
}

// Sample Connection String: "postgres://<username>:<password>@127.0.0.1:<port>"
func PostgresDBConnectFunc(connectionString string, directURL ...string) DBConnectFunc {
	direct := ""
	if len(directURL) > 0 {
		direct = directURL[0]
	}
	url, err := url.Parse(connectionString)
	if err != nil {
		// burrowDB: url.Parse quotes the raw string, password included
		panic(fmt.Errorf("invalid connection string: %s", RedactDBError(err)))
	}
	if url.Scheme != "postgres" && url.Scheme != "postgresql" {
		panic(fmt.Errorf("invalid connection string scheme: [%s], must be [postgres] or [postgresql]", url.Scheme))
	}

	return func(dbName string) (*dbx.DB, error) {
		fmt.Println("Connecting to DB:", dbName)
		// clone url and replace the db name
		urlClone := *url
		urlClone.Path = dbName
		urlClone.RawQuery = withDefaultExecMode(urlClone.Query()).Encode()
		db, err := dbx.MustOpen("pgx", urlClone.String())
		if err != nil && regexp.MustCompile(`database ".+" does not exist`).MatchString(err.Error()) {
			// A pod whose database name is wrong must not quietly create an empty one next to the real data
			// (PB_ALLOW_CREATE_DATABASE=false); operators turn creation on only for a new environment.
			if !allowCreateDatabase() {
				return nil, fmt.Errorf("database %q does not exist and PB_ALLOW_CREATE_DATABASE is false: check POSTGRES_DATA_DB and POSTGRES_AUX_DB", dbName)
			}
			fmt.Println("Database not found, creating:", dbName)
			if err := createDatabase(connectionString, direct, dbName); err != nil {
				return nil, fmt.Errorf("Failed to create database [%s]: %s, please create it manually", dbName, RedactDBError(err))
			}
			fmt.Println("Database created, reconnecting:", dbName)
			db, err = dbx.MustOpen("pgx", urlClone.String())
		}
		if err != nil {
			return nil, fmt.Errorf("failed to connect to Postgres: %s", RedactDBError(err))
		}

		return db, nil
	}
}

// allowCreateDatabase reads PB_ALLOW_CREATE_DATABASE (burrowDB: false/0/no/off all turn creation off; unset allows it).
func allowCreateDatabase() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PB_ALLOW_CREATE_DATABASE"))) {
	case "false", "0", "no", "off":
		return false
	}
	return true
}

// withDefaultExecMode sets pgx's query exec mode to cache_describe unless the connection string names one.
//
// pgx's default mode prepares every statement under a name derived from its text (stmtcache_<hash>). Behind pgbouncer's
// transaction pooling that breaks two ways. A Parse that Postgres rejects (a timestamp compared with ” fails while the
// statement is analysed) is registered by pgbouncer but not by pgx, so the next execution sends the same name again and
// pgbouncer answers `FATAL: prepared statement name is already in use` (08P01) and closes the connection (reproduced on
// pgbouncer 1.23 and 1.26). And a migration that adds a column leaves every pooled server connection holding the statement
// with the old row shape: `cached plan must not change result type` (0A000) until that connection closes.
//
// cache_describe caches the statement's description on the client and sends the statement unnamed, so there is no name
// for the pooler to track. It still fails once per connection after an additive migration (the cached description is
// stale), which pkg/dbretry retries, and which the migrate Job's pgbouncer RECONNECT removes at the source. exec shows no
// failure at all in that test but is not usable: it sends []byte arguments as bytea text, so a JSON value written to a
// jsonb column (the settings row) is stored as a string and unreadable (the settings load fails with "invalid settings db
// data"). A migration step sets its own mode (describe_exec) in the URL and keeps it.
func withDefaultExecMode(q url.Values) url.Values {
	if q.Get("default_query_exec_mode") == "" {
		q.Set("default_query_exec_mode", "cache_describe")
	}
	return q
}

func createDatabase(connectionString, directURL, dbName string) error {
	// CREATE DATABASE is an admin action: use the direct (non-pooled) DSN when there is one
	if directURL != "" {
		connectionString = directURL
	} else if direct := os.Getenv("PB_POSTGRES_DIRECT_URL"); direct != "" {
		connectionString = direct
	}
	initDB, err := dbx.MustOpen("pgx", connectionString)
	if err != nil {
		return err
	}
	defer initDB.Close()
	// Collation C compares bytes, like SQLite's BINARY, which the API's ordering and range filters
	// rely on. template0 is the only template that accepts a collation of its own.
	_, err = initDB.NewQuery(fmt.Sprintf(
		`CREATE DATABASE "%s" ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`, dbName)).Execute()
	if err != nil {
		return err
	}
	return nil
}
