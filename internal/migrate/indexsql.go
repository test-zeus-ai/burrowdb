package migrate

import (
	"sort"
	"strings"
)

// A small lexer for stored SQLite index SQL. It knows string literals and the four identifier
// quotings SQLite accepts, so rewrites never touch text inside a literal.

type tokKind int

const (
	tkWS     tokKind = iota
	tkString         // 'text' (raw kept, including quotes)
	tkQIdent         // "x", `x` or [x]; name holds the unquoted identifier
	tkWord           // bare identifier or keyword
	tkNumber
	tkOp // run of = ! < >
	tkOther
)

type sqlTok struct {
	kind tokKind
	raw  string // text as written
	name string // tkQIdent and tkWord: the identifier
}

func lexSQL(s string) []sqlTok {
	var out []sqlTok
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			j := i
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			out = append(out, sqlTok{kind: tkWS, raw: s[i:j]})
			i = j
		case c == '\'':
			j := i + 1
			for j < len(s) {
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			out = append(out, sqlTok{kind: tkString, raw: s[i:j]})
			i = j
		case c == '"' || c == '`':
			j := i + 1
			var name strings.Builder
			for j < len(s) {
				if s[j] == c {
					if j+1 < len(s) && s[j+1] == c {
						name.WriteByte(c)
						j += 2
						continue
					}
					j++
					break
				}
				name.WriteByte(s[j])
				j++
			}
			out = append(out, sqlTok{kind: tkQIdent, raw: s[i:j], name: name.String()})
			i = j
		case c == '[':
			j := strings.IndexByte(s[i:], ']')
			if j < 0 {
				j = len(s) - i - 1
			}
			out = append(out, sqlTok{kind: tkQIdent, raw: s[i : i+j+1], name: s[i+1 : i+j]})
			i += j + 1
		case isIdentStart(c):
			j := i
			for j < len(s) && (isIdentStart(s[j]) || (s[j] >= '0' && s[j] <= '9') || s[j] == '$') {
				j++
			}
			out = append(out, sqlTok{kind: tkWord, raw: s[i:j], name: s[i:j]})
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == '.') {
				j++
			}
			out = append(out, sqlTok{kind: tkNumber, raw: s[i:j]})
			i = j
		case c == '=' || c == '!' || c == '<' || c == '>':
			j := i
			for j < len(s) && (s[j] == '=' || s[j] == '!' || s[j] == '<' || s[j] == '>') {
				j++
			}
			out = append(out, sqlTok{kind: tkOp, raw: s[i:j]})
			i = j
		default:
			out = append(out, sqlTok{kind: tkOther, raw: s[i : i+1]})
			i++
		}
	}
	return out
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func pgQuote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// next returns the index of the next non-whitespace token after i, or -1.
func nextTok(toks []sqlTok, i int) int {
	for j := i + 1; j < len(toks); j++ {
		if toks[j].kind != tkWS {
			return j
		}
	}
	return -1
}

func isWord(t sqlTok, w string) bool { return t.kind == tkWord && strings.EqualFold(t.name, w) }

// whereStart returns the index of the WHERE keyword token, or -1.
func whereStart(toks []sqlTok) int {
	for i, t := range toks {
		if isWord(t, "WHERE") {
			return i
		}
	}
	return -1
}

// rewriteIndex turns stored SQLite index SQL into Postgres:
//   - backtick and [bracket] identifiers become double quoted;
//   - COLLATE NOCASE becomes COLLATE "nocase" (the collation the bootstrap creates);
//   - in a partial index predicate, a comparison of a known boolean column with the integer
//     literal 0 or 1 (=, ==, !=, <>, IS, IS NOT) gets FALSE or TRUE.
//
// String literals are never changed, and integer comparisons on other columns are left alone.
// boolCols holds the lower-cased names of the collection's boolean columns (may be nil).
func rewriteIndex(sqlText string, boolCols map[string]bool) string {
	toks := lexSQL(sqlText)
	where := whereStart(toks)
	for i := range toks {
		t := &toks[i]
		switch {
		case t.kind == tkQIdent && !strings.HasPrefix(t.raw, `"`):
			t.raw = pgQuote(t.name)
		case isWord(*t, "NOCASE"):
			// only as a collation name
			for j := i - 1; j >= 0; j-- {
				if toks[j].kind == tkWS {
					continue
				}
				if isWord(toks[j], "COLLATE") {
					t.raw = `"nocase"`
				}
				break
			}
		}
	}
	if where >= 0 {
		for i := where + 1; i < len(toks); i++ {
			t := toks[i]
			if t.kind != tkWord && t.kind != tkQIdent {
				continue
			}
			if t.kind == tkWord && isSQLKeyword(t.name) {
				continue
			}
			if !boolCols[strings.ToLower(t.name)] {
				continue
			}
			op := nextTok(toks, i)
			if op < 0 {
				continue
			}
			lit := -1
			switch {
			case toks[op].kind == tkOp:
				switch toks[op].raw {
				case "==":
					toks[op].raw = "="
					lit = nextTok(toks, op)
				case "=", "!=", "<>":
					lit = nextTok(toks, op)
				}
			case isWord(toks[op], "IS"):
				lit = nextTok(toks, op)
				if lit >= 0 && isWord(toks[lit], "NOT") {
					lit = nextTok(toks, lit)
				}
			}
			if lit < 0 || toks[lit].kind != tkNumber {
				continue
			}
			switch toks[lit].raw {
			case "1":
				toks[lit].raw = "TRUE"
			case "0":
				toks[lit].raw = "FALSE"
			}
		}
	}
	var b strings.Builder
	for _, t := range toks {
		b.WriteString(t.raw)
	}
	return b.String()
}

var sqlKeywords = map[string]bool{
	"AND": true, "OR": true, "NOT": true, "IS": true, "NULL": true, "TRUE": true, "FALSE": true,
	"WHERE": true, "IN": true, "LIKE": true, "GLOB": true, "BETWEEN": true, "COLLATE": true,
}

func isSQLKeyword(w string) bool { return sqlKeywords[strings.ToUpper(w)] }

// boolColumns returns the lower-cased names of the boolean fields of a collection import map.
func boolColumns(c sourceCollection) map[string]bool {
	out := map[string]bool{}
	fields, _ := c.Import["fields"].([]any)
	for _, f := range fields {
		m, _ := f.(map[string]any)
		if m == nil {
			continue
		}
		if typ, _ := m["type"].(string); typ == "bool" {
			if n, _ := m["name"].(string); n != "" {
				out[strings.ToLower(n)] = true
			}
		}
	}
	return out
}

// indexSignature summarises what an index definition means for verify: whether it is unique,
// whether it is partial, and the string and numeric literals of its predicate. Postgres rewrites
// index SQL when it stores it (casts, parentheses, schema), so the literals are what can be
// compared reliably, and they are what a broken predicate rewrite changes.
type indexSignature struct {
	Unique  bool
	Partial bool
	Strings []string
	Numbers []string
	Bools   []string
}

func signatureOf(sqlText string) indexSignature {
	toks := lexSQL(sqlText)
	var sig indexSignature
	for i, t := range toks {
		if isWord(t, "UNIQUE") {
			sig.Unique = true
		}
		if isWord(t, "WHERE") {
			sig.Partial = true
			pred := toks[i+1:]
			for k, p := range pred {
				switch {
				case p.kind == tkString && castFollows(pred, k) && isNumeric(strings.Trim(p.raw, "'")):
					// Postgres stores a negative constant as '-1'::integer
					sig.Numbers = append(sig.Numbers, strings.Trim(p.raw, "'"))
				case p.kind == tkString:
					sig.Strings = append(sig.Strings, p.raw)
				case p.kind == tkNumber:
					n := p.raw
					if k > 0 && pred[k-1].raw == "-" {
						n = "-" + n
					}
					sig.Numbers = append(sig.Numbers, n)
				case isWord(p, "TRUE") || isWord(p, "FALSE"):
					sig.Bools = append(sig.Bools, strings.ToLower(p.name))
				}
			}
			break
		}
	}
	sort.Strings(sig.Strings)
	sort.Strings(sig.Numbers)
	sort.Strings(sig.Bools)
	return sig
}

func castFollows(toks []sqlTok, i int) bool {
	return i+2 < len(toks) && toks[i+1].raw == ":" && toks[i+2].raw == ":"
}

func isNumeric(s string) bool {
	s = strings.TrimPrefix(s, "-")
	if s == "" {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && c != '.' {
			return false
		}
	}
	return true
}

func (a indexSignature) equal(b indexSignature) bool {
	eq := func(x, y []string) bool {
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if x[i] != y[i] {
				return false
			}
		}
		return true
	}
	return a.Unique == b.Unique && a.Partial == b.Partial && eq(a.Strings, b.Strings) &&
		eq(a.Numbers, b.Numbers) && eq(a.Bools, b.Bools)
}
