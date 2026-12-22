package apis

import (
	"encoding/json/v2"
	"net/http"
	"regexp"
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
	params   string // the query and header values that the check can read, JSON
}

// realtimeAuthKey holds the parts of the in-memory auth record that a rule reads without going to the database
// (see plainRequestAuthFields in core). Every other @request.auth field is read from its row, found by collection and id.
type realtimeAuthKey struct {
	// The object, not its id: the auth fields are resolved through it, and a client that connected before a collection
	// change still has the old one.
	collection      *core.Collection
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

type realtimeAccessCheck func() (bool, error)

// allows runs the check on its own. A check that fails denies.
func (check realtimeAccessCheck) allows() bool {
	allowed, err := check()
	return allowed && err == nil
}

func newRealtimeAccessChecks(app core.App, record *core.Record) *realtimeAccessChecks {
	return &realtimeAccessChecks{app: app, record: record, answers: map[realtimeAccessKey]*realtimeAccessAnswer{}}
}

// canAccess checks if the subscription client has access to the record: the API rule, then the client-side filter (if any).
func (c *realtimeAccessChecks) canAccess(requestInfo *core.RequestInfo, accessRule *string) bool {
	return c.passesRule(requestInfo, accessRule) && c.passesFilter(requestInfo)
}

func (c *realtimeAccessChecks) passesRule(requestInfo *core.RequestInfo, accessRule *string) bool {
	check := realtimeAccessCheck(func() (bool, error) { return c.app.CanAccessRecord(c.record, requestInfo, accessRule) })

	// answered without a query, or not with the inputs that the key knows
	if accessRule == nil || *accessRule == "" || requestInfo.HasSuperuserAuth() || !isPlainRealtimeRequest(requestInfo) {
		return check.allows()
	}

	key := realtimeAccessKey{expr: *accessRule}
	if strings.Contains(*accessRule, "@request.auth") {
		key.auth = newRealtimeAuthKey(requestInfo.Auth)
	}
	var ok bool
	if key.params, ok = realtimeParamsKey(realtimeRuleParams(*accessRule, requestInfo)); !ok {
		return check.allows()
	}

	return c.answer(key, check)
}

func (c *realtimeAccessChecks) passesFilter(requestInfo *core.RequestInfo) bool {
	filter := requestInfo.Query[search.FilterQueryParam]
	if filter == "" {
		return true
	}

	// depends on the auth state and on more than the filter, and needs no query
	if checkForSuperuserOnlyRuleFields(requestInfo) != nil {
		return false
	}

	check := realtimeAccessCheck(func() (bool, error) { return realtimeMatchesFilter(c.app, c.record, requestInfo, filter) })
	if !isPlainRealtimeRequest(requestInfo) {
		return check.allows()
	}

	key := realtimeAccessKey{isFilter: true, expr: filter}

	// A filter with a "." can go through a relation and pull in the list rule of the related collection, which can read
	// any part of the request. Without one it reads the record only and has one answer for everybody.
	if strings.Contains(filter, ".") {
		key.auth = newRealtimeAuthKey(requestInfo.Auth)
		var ok bool
		if key.params, ok = realtimeParamsKey(requestInfo.Query, requestInfo.Headers); !ok {
			return check.allows()
		}
	}

	return c.answer(key, check)
}

// isPlainRealtimeRequest reports whether the parts of the request that realtimeAccessKey leaves out are the ones that
// every subscription starts with. OnRecordEnrich hooks run before the manage rule is checked and can change them.
func isPlainRealtimeRequest(requestInfo *core.RequestInfo) bool {
	return requestInfo.Context == core.RequestInfoContextRealtime && requestInfo.Method == http.MethodGet && len(requestInfo.Body) == 0
}

// answer returns the known answer for key or runs check. A failed check denies its own subscription only: after it, equal
// checks run on their own and side by side, as they would without sharing.
func (c *realtimeAccessChecks) answer(key realtimeAccessKey, check realtimeAccessCheck) bool {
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

	return check.allows()
}

// share runs check for the first caller and gives the others its answer. It is not done when there is none to share.
func (a *realtimeAccessAnswer) share(check realtimeAccessCheck) (allowed, done bool) {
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
		collection:      auth.Collection(),
		id:              auth.Id,
		email:           auth.Email(),
		emailVisibility: auth.EmailVisibility(),
		verified:        auth.Verified(),
	}
}

// realtimeRuleParamNames finds the query and header values that a rule names: @request.query.NAME, @request.headers.NAME.
var realtimeRuleParamNames = regexp.MustCompile(`@request\.(query|headers)\.(\w+)`)

// realtimeRuleParams returns the query and header values that the rule reads. One that is not set is left out, because
// a rule can tell it from an empty one (":isset").
func realtimeRuleParams(rule string, requestInfo *core.RequestInfo) (query, headers map[string]string) {
	for _, m := range realtimeRuleParamNames.FindAllStringSubmatch(rule, -1) {
		from, to := requestInfo.Query, &query
		if m[1] == "headers" {
			from, to = requestInfo.Headers, &headers
		}
		if v, ok := from[m[2]]; ok {
			if *to == nil {
				*to = map[string]string{}
			}
			(*to)[m[2]] = v
		}
	}
	return query, headers
}

func realtimeParamsKey(query, headers map[string]string) (string, bool) {
	if len(query) == 0 && len(headers) == 0 {
		return "", true
	}
	raw, err := json.Marshal([]map[string]string{query, headers}, json.Deterministic(true))
	return string(raw), err == nil
}
