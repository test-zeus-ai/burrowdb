package search

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ganigeorgiev/fexpr"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/tools/security"
)

// PostgreSQL only.
//
// SQLite compares a column with a literal of another type by its type affinity rules and never fails: a
// text column equals the digits of a number, a boolean is the integer 1 or 0, any number is smaller than
// any text, a date is the text it is stored as. PostgreSQL refuses most of these pairs ("operator does
// not exist", "invalid input syntax"). Clients send them: the public SDK and CLI turn any field, operator
// and value the caller names into a filter, and the UI builds some by hand. alignOperands rewrites the
// literal side (or answers the comparison outright) so the filter returns what it returned on SQLite.
//
// Only a plain, single-valued column against a literal is rewritten; every other shape is left alone.

type columnKind int

const (
	kindOther columnKind = iota
	kindText             // text, editor, email, url, select, relation, file: TEXT affinity
	kindDate             // date, autodate: stored as text in SQLite, TIMESTAMP in PostgreSQL
	kindNumber
	kindBool
)

func kindOfColumn(columnType string) columnKind {
	switch columnType {
	case "text", "editor", "email", "url", "select", "relation", "file", "password":
		return kindText
	case "date", "autodate":
		return kindDate
	case "number":
		return kindNumber
	case "bool":
		return kindBool
	}
	return kindOther
}

type literalKind int

const (
	litOther literalKind = iota
	litNumber
	litBool
	litEmpty   // the empty string
	litText    // a text parameter (not empty)
	litNumText // a text parameter that reads as a number
)

func classifyLiteral(r *ResolverResult) (literalKind, string) {
	id := strings.TrimSpace(r.Identifier)
	switch strings.ToLower(id) {
	case "true":
		return litBool, "1"
	case "false":
		return litBool, "0"
	}
	if len(r.Params) == 0 {
		if id == "''" {
			return litEmpty, ""
		}
		if f, err := strconv.ParseFloat(id, 64); err == nil {
			return litNumber, sqliteRealText(f)
		}
		return litOther, ""
	}
	if len(r.Params) == 1 && strings.HasPrefix(id, "{:") && strings.HasSuffix(id, "}") {
		for _, p := range r.Params {
			if s, ok := p.(string); ok && s != "" {
				if _, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
					return litNumText, s
				}
				return litText, s
			}
		}
	}
	return litOther, ""
}

// sqliteRealText is the text SQLite makes of a number the filter bound as a REAL, which is how PocketBase
// on SQLite sends every number: 5 becomes '5.0', 2.5 stays '2.5'. A text column compared with a number is
// compared with that text, so the digits of an integer never match `5`.
func sqliteRealText(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func textParam(s string) *ResolverResult {
	placeholder := "t" + security.PseudorandomString(8)
	return &ResolverResult{Identifier: "{:" + placeholder + "}", Params: dbx.Params{placeholder: s}}
}

// timestampLayouts are the forms in which PostgreSQL (and PocketBase) read a date literal.
var timestampLayouts = []string{
	"2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05",
	time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02",
}

func isTimestamp(s string) bool {
	s = strings.TrimSpace(s)
	for _, layout := range timestampLayouts {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

// numberVsText is what SQLite answers when a number column meets text that is not a number: every
// number is smaller than every text.
func numberVsText(op fexpr.SignOp) (answer bool, ok bool) {
	switch op {
	case fexpr.SignEq, fexpr.SignAnyEq, fexpr.SignGt, fexpr.SignAnyGt, fexpr.SignGte, fexpr.SignAnyGte:
		return false, true
	case fexpr.SignNeq, fexpr.SignAnyNeq, fexpr.SignLt, fexpr.SignAnyLt, fexpr.SignLte, fexpr.SignAnyLte:
		return true, true
	}
	return false, false
}

func isComparisonOp(op fexpr.SignOp) bool {
	_, ok := numberVsText(op)
	return ok
}

// alignOperands returns the operands to build the comparison from, or an expression that answers it.
func alignOperands(left *ResolverResult, op fexpr.SignOp, right *ResolverResult) (*ResolverResult, *ResolverResult, dbx.Expression) {
	if !isComparisonOp(op) || left.ColumnType == "" || right.ColumnType != "" {
		return left, right, nil
	}
	col := kindOfColumn(left.ColumnType)
	if col == kindOther {
		return left, right, nil
	}
	lk, text := classifyLiteral(right)
	if lk == litOther {
		return left, right, nil
	}

	aligned := *left
	switch col {
	case kindText:
		switch lk {
		case litNumber, litBool:
			return left, textParam(text), nil
		}
	case kindDate:
		switch lk {
		case litEmpty:
			return dateAsText(&aligned), right, nil
		case litNumber, litBool:
			// a date is text in SQLite: it is compared with the digits
			return dateAsText(&aligned), textParam(text), nil
		case litText, litNumText:
			if !isTimestamp(text) {
				return dateAsText(&aligned), right, nil
			}
		}
	case kindNumber:
		switch lk {
		case litEmpty:
			if answer, ok := numberVsText(op); ok {
				return nil, nil, constantExpr(answer)
			}
		case litBool:
			return left, &ResolverResult{Identifier: text}, nil
		case litText:
			if answer, ok := numberVsText(op); ok {
				return nil, nil, constantExpr(answer)
			}
		}
	case kindBool:
		switch lk {
		case litEmpty:
			if answer, ok := numberVsText(op); ok {
				return nil, nil, constantExpr(answer)
			}
		case litNumber:
			aligned.Identifier = "(" + left.Identifier + "::int)"
			return &aligned, right, nil
		case litNumText:
			aligned.Identifier = "(" + left.Identifier + "::int)"
			return &aligned, &ResolverResult{Identifier: strings.TrimSpace(text)}, nil
		case litText:
			if answer, ok := numberVsText(op); ok {
				return nil, nil, constantExpr(answer)
			}
		}
	}
	return left, right, nil
}

func dateAsText(col *ResolverResult) *ResolverResult {
	col.Identifier = dateText(col.Identifier)
	return col
}

// dateText is a date column as SQLite stores it: 'YYYY-MM-DD HH:MM:SS.mmmZ', and ” when unset. The column
// is read through text so that it also works for a date stored as text.
func dateText(identifier string) string {
	return fmt.Sprintf(`COALESCE(to_char(NULLIF((%s)::text, '')::timestamp, 'YYYY-MM-DD HH24:MI:SS.MS"Z"'), '')`, identifier)
}

func constantExpr(answer bool) dbx.Expression {
	if answer {
		return dbx.NewExp("TRUE")
	}
	return dbx.NewExp("FALSE")
}
