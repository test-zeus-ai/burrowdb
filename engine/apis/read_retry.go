package apis

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"os"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

// ReadRetryBudget is how long a read (record list or view) keeps trying while the database is unavailable before the request
// is answered 503. It covers a pooled connection that was cut by a failover or a restart and a pooler that has not yet
// reconnected, which clear in a second or two; it is deliberately short because every waiting request holds a client, and
// shorter than the pooler's own query wait (15 s) so the two never add up: a read that already waited for the pooler
// has used the budget and is answered at once.
//
// PB_READ_RETRY_BUDGET (a Go duration, "0s" for none) sets it per deployment: a longer budget (about 15 s) holds requests through
// a short restart at the cost of holding every client that long, a shorter one fails faster. Default 3 s.
var ReadRetryBudget = readRetryBudgetFromEnv()

func readRetryBudgetFromEnv() time.Duration {
	const def = 3 * time.Second
	raw := os.Getenv("PB_READ_RETRY_BUDGET")
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		slog.Warn("PB_READ_RETRY_BUDGET is not a duration of zero or more, using the default", "value", raw, "default", def)
		return def
	}
	return d
}

const (
	readRetryBase = 100 * time.Millisecond
	readRetryMax  = 800 * time.Millisecond
)

// retryRead runs fn, again with backoff while it fails because the database is unavailable, until the budget or the request
// context is used up. Reads only: a write that failed in an unknown state must not be repeated. A saturated pooler is not
// retried (the retries would join its queue), and neither is anything else that is not the database being unavailable.
//
// It returns how many times fn was run again, so the request log can say the answer cost retries.
func retryRead(ctx context.Context, fn func() error) (retries int, err error) {
	start := time.Now()
	delay := readRetryBase
	for {
		err = fn()
		if err == nil || !router.IsDatabaseUnavailable(err) || router.IsDatabaseSaturated(err) {
			return retries, err
		}
		wait := delay + time.Duration(rand.Int64N(int64(delay/2)+1))
		if time.Since(start)+wait > ReadRetryBudget || ctx.Err() != nil {
			return retries, err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return retries, err
		case <-timer.C:
		}
		retries++
		if delay *= 2; delay > readRetryMax {
			delay = readRetryMax
		}
	}
}

// noteReadRetries records on the request's log entry how many times the read was repeated. The entry is written once, with the
// status of the final response (see logRequest), so a retried read that succeeded shows 200 and its retry count.
func noteReadRetries(e *core.RequestEvent, retries int) {
	if retries == 0 {
		return
	}
	meta, _ := e.Get(RequestEventKeyLogMeta).(map[string]any)
	merged := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		merged[k] = v
	}
	merged["dbReadRetries"] = retries
	e.Set(RequestEventKeyLogMeta, merged)
}
