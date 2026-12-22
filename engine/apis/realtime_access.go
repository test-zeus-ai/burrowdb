package apis

import (
	"encoding/json/v2"
	"strings"
	"sync"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/search"
)

// realtimeAccessChecks answers the access checks of one broadcast (burrowDB).
//
// A record write checks the API rule and the client filter for every subscription in the cluster, each with its own
// query. Most of them ask the same question: a rule that does not look at the request has one answer for all subscribers,
// and a rule on the auth record has one answer per user, however many tabs they have open. Equal questions share one query.
//
// It must not outlive the broadcast: the answers hold for one record in one state.
type realtimeAccessChecks struct {
	app    core.App
	record *core.Record

	mu      sync.Mutex
	answers map[realtimeAccessKey]*realtimeAccessAnswer
}

// realtimeAccessKey holds everything that an access check can read, apart from the record.
type realtimeAccessKey struct {
	isFilter bool
	expr     string
	auth     realtimeAuthKey
	params   string // query and headers, JSON
}

// realtimeAuthKey holds the parts of the in-memory auth record that a rule reads without going to the database
// (see plainRequestAuthFields in core). Every other @request.auth field is read from its row, found by collection and id.
type realtimeAuthKey struct {
	isSet           bool
	collectionId    string
	collectionName  string
	id              string
	email           string
	emailVisibility bool
	verified        bool
}

type realtimeAccessAnswer struct {
	mu      sync.Mutex // held during the first check, so equal checks of other chunks wait for its answer
	isKnown bool
	allowed bool
	failed  bool // the first check failed: there is no answer to share
}

func newRealtimeAccessChecks(app core.App, record *core.Record) *realtimeAccessChecks {
	return &realtimeAccessChecks{app: app, record: record, answers: map[realtimeAccessKey]*realtimeAccessAnswer{}}
}

// canAccess checks if the subscription client has access to the record: the API rule, then the client-side filter (if any).
func (c *realtimeAccessChecks) canAccess(requestInfo *core.RequestInfo, accessRule *string) bool {
	return c.passesRule(requestInfo, accessRule) && c.passesFilter(requestInfo)
}

func (c *realtimeAccessChecks) passesRule(requestInfo *core.RequestInfo, accessRule *string) bool {
	check := func() (bool, error) { return c.app.CanAccessRecord(c.record, requestInfo, accessRule) }

	// answered without a query
	if accessRule == nil || *accessRule == "" || requestInfo.HasSuperuserAuth() {
		allowed, err := check()
		return allowed && err == nil
	}

	key := realtimeAccessKey{expr: *accessRule}
	if strings.Contains(*accessRule, "@request.auth") {
		key.auth = newRealtimeAuthKey(requestInfo.Auth)
	}
	if strings.Contains(*accessRule, "@request.query") || strings.Contains(*accessRule, "@request.headers") {
		var ok bool
		if key.params, ok = realtimeParamsKey(requestInfo); !ok {
			allowed, err := check()
			return allowed && err == nil
		}
	}

	return c.answer(key, check)
}

func (c *realtimeAccessChecks) passesFilter(requestInfo *core.RequestInfo) bool {
	filter := requestInfo.Query[search.FilterQueryParam]
	if filter == "" {
		return true
	}

	check := func() (bool, error) { return realtimeMatchesFilter(c.app, c.record, requestInfo, filter) }

	// The filter can pull in the list rules of the collections it joins, and those can read any part of the request.
	params, ok := realtimeParamsKey(requestInfo)
	if !ok {
		allowed, err := check()
		return allowed && err == nil
	}

	return c.answer(realtimeAccessKey{
		isFilter: true,
		expr:     filter,
		auth:     newRealtimeAuthKey(requestInfo.Auth),
		params:   params,
	}, check)
}

// answer returns the known answer for key or runs check. A failed check denies its own subscription only: after it, equal
// checks run on their own and side by side, as they would without sharing.
func (c *realtimeAccessChecks) answer(key realtimeAccessKey, check func() (bool, error)) bool {
	c.mu.Lock()
	a := c.answers[key]
	if a == nil {
		a = &realtimeAccessAnswer{}
		c.answers[key] = a
	}
	c.mu.Unlock()

	if allowed, done := a.share(check); done {
		return allowed
	}

	allowed, err := check()
	return allowed && err == nil
}

// share runs check for the first caller and gives the others its answer. It is not done when there is none to share.
func (a *realtimeAccessAnswer) share(check func() (bool, error)) (allowed, done bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.isKnown || a.failed {
		return a.allowed, a.isKnown
	}

	allowed, err := check()
	if err != nil {
		a.failed = true
		return false, true
	}
	a.isKnown, a.allowed = true, allowed

	return allowed, true
}

func newRealtimeAuthKey(auth *core.Record) realtimeAuthKey {
	if auth == nil {
		return realtimeAuthKey{}
	}
	return realtimeAuthKey{
		isSet:           true,
		collectionId:    auth.Collection().Id,
		collectionName:  auth.Collection().Name,
		id:              auth.Id,
		email:           auth.Email(),
		emailVisibility: auth.EmailVisibility(),
		verified:        auth.Verified(),
	}
}

func realtimeParamsKey(requestInfo *core.RequestInfo) (string, bool) {
	raw, err := json.Marshal([]map[string]string{requestInfo.Query, requestInfo.Headers}, json.Deterministic(true))
	return string(raw), err == nil
}
