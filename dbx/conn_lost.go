package dbx

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"
)

// ConnectionLostError marks an error from a statement whose connection to the database broke while it ran: the
// server or a pooler in front of it closed the connection (a restart, a failover, a pooler reload). Drivers report
// that as a bare network error with no SQLSTATE; this gives it the SQLSTATE of a connection failure (08006), so
// callers can tell it from a bad request and answer or retry it as the database being unavailable.
type ConnectionLostError struct{ Err error }

func (e *ConnectionLostError) Error() string    { return "database connection lost: " + e.Err.Error() }
func (e *ConnectionLostError) Unwrap() error    { return e.Err }
func (e *ConnectionLostError) SQLState() string { return "08006" }

// markConnectionLost wraps err in a ConnectionLostError when it is a broken connection.
func markConnectionLost(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var already *ConnectionLostError
	if errors.As(err, &already) {
		return err
	}
	var sqlStater interface{ SQLState() string }
	if errors.As(err, &sqlStater) {
		return err // the server answered; its SQLSTATE says what happened
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNREFUSED) {
		return &ConnectionLostError{Err: err}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return &ConnectionLostError{Err: err}
	}
	return err
}
