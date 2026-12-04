package dbx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
)

type pgErr struct{}

func (pgErr) Error() string    { return "ERROR: syntax error (SQLSTATE 42601)" }
func (pgErr) SQLState() string { return "42601" }

func TestMarkConnectionLost(t *testing.T) {
	lost := []error{
		io.ErrUnexpectedEOF,
		fmt.Errorf("read: %w", io.ErrUnexpectedEOF),
		syscall.ECONNRESET,
		&net.OpError{Op: "read", Err: syscall.ECONNRESET},
	}
	for _, err := range lost {
		got := markConnectionLost(err)
		var cl *ConnectionLostError
		if !errors.As(got, &cl) || cl.SQLState() != "08006" || !errors.Is(got, err) {
			t.Errorf("%v: want a ConnectionLostError (08006) wrapping it, got %T %v", err, got, got)
		}
		if again := markConnectionLost(got); again != got {
			t.Errorf("%v: wrapped twice", err)
		}
	}
	for _, err := range []error{nil, context.Canceled, context.DeadlineExceeded, pgErr{}, errors.New("no rows")} {
		if got := markConnectionLost(err); got != err {
			t.Errorf("%v must be left as it is, got %v", err, got)
		}
	}
}
