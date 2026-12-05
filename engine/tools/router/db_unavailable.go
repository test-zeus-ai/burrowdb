package router

import (
	"database/sql/driver"
	"errors"
	"net/http"
	"strings"
)

// DatabaseUnavailableMessage is the public text of the 503 given when the database cannot be reached.
//
// burrowDB: a write cut off by the outage may have committed before the connection dropped, so the text does not tell
// clients to retry blindly: reads and idempotent requests can be sent again, a create should be checked first.
const DatabaseUnavailableMessage = "The database is temporarily unavailable. Reads can be retried; a write may already have been applied, so check before sending it again."

type sqlStater interface{ SQLState() string }

func sqlState(err error) string {
	var s sqlStater
	if errors.As(err, &s) {
		return s.SQLState()
	}
	return ""
}

// unavailableFragments are the words of errors that only a database driver or the pooler produces, for errors that carry no
// SQLSTATE. Generic network words ("unexpected EOF", "connection reset by peer", "broken pipe", "connection refused") are left
// out on purpose: a client that sends a truncated body or hangs up, or a handler's call to another service, produces them too,
// and none of those is the database being unavailable.
var unavailableFragments = []string{
	"bad connection",                                                                                                                   // database/sql: driver: bad connection
	"conn closed", "conn busy", "failed to connect to `", "server closed the connection unexpectedly", "terminating connection due to", // pgx
	// pgbouncer's own words, which also carry SQLSTATE 08P01 when they come through a driver
	"server login has been failing", "server_login_retry", "query_wait_timeout", "no more connections allowed",
	"pgbouncer cannot connect to server",
	"database is closed", // database/sql after Close
}

// saturationFragments mark an unavailability that is load, not an outage: retrying adds to it.
var saturationFragments = []string{"query_wait_timeout", "no more connections allowed", "too many connections", "too many clients"}

// IsDatabaseUnavailable reports an error that means the database (or the pooler in front of it) could not serve the request
// whatever its content: a connection that failed or was cut (SQLSTATE class 08), a shutdown or crash recovery
// (57P01, 57P02, 57P03, an RDS reboot or failover), too many connections (53300), or the pooler failing to log in to the
// server. The request is fine and succeeds when sent again, so it is answered 503, not 400 or 404.
func IsDatabaseUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) {
		return true
	}
	if state := sqlState(err); len(state) == 5 {
		switch {
		case strings.HasPrefix(state, "08"), state == "53300", state == "57P01", state == "57P02", state == "57P03":
			return true
		}
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, f := range unavailableFragments {
		if strings.Contains(msg, f) {
			return true
		}
	}
	return false
}

// IsDatabaseSaturated reports an unavailability caused by load (the pooler's queue wait ran out, no connection left):
// the answer is still 503, but an immediate retry would only add to the queue.
func IsDatabaseSaturated(err error) bool {
	if err == nil {
		return false
	}
	if sqlState(err) == "53300" {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, f := range saturationFragments {
		if strings.Contains(msg, f) {
			return true
		}
	}
	return false
}

// asDatabaseUnavailable returns the 503 for err, or nil when err is not the database being unavailable. It looks at the
// error and at the raw error an ApiError carries, because PocketBase wraps most query failures in a 400.
func asDatabaseUnavailable(err error, apiErr *ApiError) *ApiError {
	cause := err
	if apiErr != nil {
		if raw, ok := apiErr.rawData.(error); ok {
			cause = raw
		}
		switch apiErr.Status {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError:
		default:
			return nil // 401, 403, 429 and the others were decided on purpose
		}
	}
	if !IsDatabaseUnavailable(cause) && !IsDatabaseUnavailable(err) {
		return nil
	}
	return NewApiError(http.StatusServiceUnavailable, DatabaseUnavailableMessage, cause)
}
