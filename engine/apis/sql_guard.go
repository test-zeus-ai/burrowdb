package apis

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// burrowDB: guards for the superuser SQL console on PostgreSQL.
//
// The console runs with the app's database role, so the role is the real boundary: it must not be a PostgreSQL
// superuser (see docs/guide/operations.md). These guards are defence in depth on top of that:
//
//   - BURROW_SQL_CONSOLE=off|readonly|readwrite (default readwrite) turns the console off, or limits it to reads;
//   - every statement runs in a transaction, reads in a READ ONLY one, so a CTE that writes cannot slip past a
//     read classification and nothing commits halfway;
//   - SET LOCAL statement_timeout (BURROW_SQL_CONSOLE_TIMEOUT, default 30s, at most 3m) ends with the transaction,
//     so a timeout or any other setting never stays on a pooled connection;
//   - statements and functions that reach the database server's files, processes or roles are refused.

type sqlConsoleMode int

const (
	sqlConsoleReadWrite sqlConsoleMode = iota
	sqlConsoleReadOnly
	sqlConsoleOff
)

const defaultSQLConsoleTimeout = 30 * time.Second

type sqlConsoleGuard struct {
	enabled bool // PostgreSQL only; SQLite keeps the upstream behaviour
	mode    sqlConsoleMode
	timeout time.Duration
}

func sqlConsoleGuardFor(app core.App) sqlConsoleGuard {
	g := sqlConsoleGuard{mode: sqlConsoleReadWrite, timeout: defaultSQLConsoleTimeout}
	g.enabled = core.IsPostgresApp(app)
	switch strings.ToLower(strings.TrimSpace(os.Getenv("BURROW_SQL_CONSOLE"))) {
	case "off", "false", "0", "no", "disabled":
		g.mode = sqlConsoleOff
	case "readonly", "read-only", "ro":
		g.mode = sqlConsoleReadOnly
	}
	if d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("BURROW_SQL_CONSOLE_TIMEOUT"))); err == nil && d > 0 {
		g.timeout = min(d, runSQLMaxTimeout)
	}
	return g
}

// check refuses the statements and functions on the deny-list (PostgreSQL only).
func (g sqlConsoleGuard) check(query string) error {
	if !g.enabled {
		return nil
	}
	return checkSQLDenyList(query)
}

var (
	// function names are matched on the raw text, string literals included, so query_to_xml('select pg_read_file(...)')
	// is caught too
	deniedSQLFunctions = regexp.MustCompile(`(?i)\b(pg_read_file|pg_read_binary_file|pg_ls_dir|pg_ls_logdir|pg_ls_waldir|pg_ls_tmpdir|pg_ls_archive_statusdir|pg_stat_file|pg_file_write|pg_file_rename|pg_file_unlink|pg_logdir_ls|lo_import|lo_export|lo_from_bytea|dblink\w*|query_to_xml\w*|cursor_to_xml\w*|pg_reload_conf|pg_rotate_logfile|pg_promote|set_config)\s*\(`)
	// statement shapes are matched on the text with literals and comments removed
	deniedSQLStatements = []struct {
		re   *regexp.Regexp
		what string
	}{
		{regexp.MustCompile(`(?i)(^|;)\s*copy\b`), "COPY"},
		{regexp.MustCompile(`(?i)(^|;)\s*do\b`), "DO blocks"},
		{regexp.MustCompile(`(?i)(^|;)\s*load\b`), "LOAD"},
		{regexp.MustCompile(`(?i)\balter\s+system\b`), "ALTER SYSTEM"},
		{regexp.MustCompile(`(?i)\b(create|alter)\s+(or\s+replace\s+)?(trusted\s+)?(procedural\s+)?(extension|language|function|procedure|event\s+trigger|server|foreign\s+data\s+wrapper|user\s+mapping)\b`), "creating extensions, languages, functions or foreign servers"},
		{regexp.MustCompile(`(?i)\b(create|alter|drop)\s+(role|user|group)\b`), "role management"},
		{regexp.MustCompile(`(?i)\bset\s+(session\s+|local\s+)?(role|session\s+authorization)\b`), "SET ROLE"},
		{regexp.MustCompile(`(?i)\b(grant|revoke)\b`), "GRANT/REVOKE"},
		{regexp.MustCompile(`(?i)\b(create|drop|alter)\s+database\b`), "database management"},
		{regexp.MustCompile(`(?i)\b(create|alter|drop)\s+tablespace\b`), "tablespaces"},
	}
)

func checkSQLDenyList(query string) error {
	if m := deniedSQLFunctions.FindStringSubmatch(query); m != nil {
		return fmt.Errorf("the SQL console does not allow %s()", strings.ToLower(m[1]))
	}
	bare := stripSQLLiterals(query)
	for _, d := range deniedSQLStatements {
		if d.re.MatchString(bare) {
			return fmt.Errorf("the SQL console does not allow %s", d.what)
		}
	}
	// a session-level SET or RESET would outlive the transaction and stay on a pooled connection
	for _, m := range sqlSetRe.FindAllStringSubmatch(bare, -1) {
		if next := strings.ToLower(m[2]); m[1] == "" || (next != "local" && next != "transaction" && next != "constraints") {
			return fmt.Errorf("the SQL console only allows SET LOCAL (a session setting would stay on a pooled connection)")
		}
	}
	return nil
}

// (^|;) SET|RESET <next word>; group 1 is empty for RESET
var sqlSetRe = regexp.MustCompile(`(?i)(?:^|;)\s*(?:(set)|reset)\b\s*([A-Za-z_]*)`)

// stripSQLLiterals blanks string literals ('...', E'...', $tag$...$tag$), quoted identifiers and comments, so
// keyword checks do not match text inside them.
func stripSQLLiterals(q string) string {
	var b strings.Builder
	b.Grow(len(q))
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == '-' && i+1 < len(q) && q[i+1] == '-':
			for i < len(q) && q[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && i+1 < len(q) && q[i+1] == '*':
			depth := 0
			for i < len(q) {
				if i+1 < len(q) && q[i] == '/' && q[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if i+1 < len(q) && q[i] == '*' && q[i+1] == '/' {
					depth--
					i += 2
					if depth == 0 {
						break
					}
					continue
				}
				i++
			}
			b.WriteByte(' ')
		case c == '\'' || c == '"':
			i++
			for i < len(q) {
				if q[i] == c {
					if i+1 < len(q) && q[i+1] == c { // doubled quote
						i += 2
						continue
					}
					i++
					break
				}
				if c == '\'' && q[i] == '\\' && i+1 < len(q) { // E'...' escapes; harmless for standard strings
					i += 2
					continue
				}
				i++
			}
			b.WriteString(" x ")
		case c == '$':
			if tag, ok := dollarTag(q[i:]); ok {
				end := strings.Index(q[i+len(tag):], tag)
				if end < 0 {
					i = len(q)
				} else {
					i += len(tag) + end + len(tag)
				}
				b.WriteString(" x ")
				continue
			}
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

var dollarTagRe = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z0-9_]*)?\$`)

func dollarTag(s string) (string, bool) {
	m := dollarTagRe.FindString(s)
	return m, m != ""
}

type sqlKind struct {
	readOnly    bool // safe to run in a READ ONLY transaction
	returnsRows bool // run as a query and return its rows
}

var (
	firstSQLWordRe = regexp.MustCompile(`^[\s(]*([A-Za-z]+)`)
	sqlDMLRe       = regexp.MustCompile(`(?i)\b(insert|update|delete|merge)\b`)
	sqlLockRe      = regexp.MustCompile(`(?i)\bfor\s+(update|no\s+key\s+update|share|key\s+share)\b`)
	sqlReturningRe = regexp.MustCompile(`(?i)\breturning\b`)
	sqlIntoRe      = regexp.MustCompile(`(?i)\binto\b`)
	sqlAnalyzeRe   = regexp.MustCompile(`(?i)^\s*explain\s*(\(([^)]*\banalyze\b)|analyze\b)`)
)

// classifySQL decides how a console statement runs. Anything not recognised as a read is a write, which runs in a
// read-write transaction; a read runs in a READ ONLY one, so a misclassified write fails instead of committing.
func classifySQL(query string) sqlKind {
	bare := stripSQLLiterals(query)
	m := firstSQLWordRe.FindStringSubmatch(bare)
	if m == nil {
		return sqlKind{}
	}
	switch strings.ToUpper(m[1]) {
	case "SELECT", "VALUES", "TABLE":
		// SELECT ... INTO creates a table; SELECT ... FOR UPDATE takes row locks (not allowed read-only)
		ro := !sqlIntoRe.MatchString(bare) && !sqlLockRe.MatchString(bare)
		return sqlKind{readOnly: ro, returnsRows: true}
	case "WITH":
		// a data-modifying CTE still returns rows
		ro := !sqlDMLRe.MatchString(bare) && !sqlIntoRe.MatchString(bare) && !sqlLockRe.MatchString(bare)
		return sqlKind{readOnly: ro, returnsRows: true}
	case "SHOW":
		return sqlKind{readOnly: true, returnsRows: true}
	case "EXPLAIN":
		// EXPLAIN ANALYZE executes the statement
		ro := !sqlAnalyzeRe.MatchString(bare) || !sqlDMLRe.MatchString(bare)
		return sqlKind{readOnly: ro, returnsRows: true}
	case "INSERT", "UPDATE", "DELETE", "MERGE":
		return sqlKind{returnsRows: sqlReturningRe.MatchString(bare)}
	}
	return sqlKind{}
}
