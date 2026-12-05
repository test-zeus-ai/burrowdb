package apis

import (
	"regexp"
	"strings"
	"testing"
)

func TestChannelIdForStaysAValidShortIdentifier(t *testing.T) {
	t.Parallel()

	valid := regexp.MustCompile(`^c_[a-z0-9_]*_[a-z0-9]{5}$`)
	long := strings.Repeat("burrowdb-api-7d9f8c6b5-", 3) + "x2k4m" // 74 characters, past a pod name's 63
	cases := []string{"", "host", "My-Host.Example", long, long + "y", strings.Repeat("é", 40)}
	seen := map[string]string{}
	for _, h := range cases {
		id := channelIdFor(h, "ab12c")
		if len(id) >= 64 || len(id) > 2+channelHostMax+6 {
			t.Errorf("%q: channel id %q is %d bytes", h, id, len(id))
		}
		if !valid.MatchString(id) {
			t.Errorf("%q: channel id %q is not a plain identifier", h, id)
		}
		if prev, dup := seen[id]; dup {
			t.Errorf("hostnames %q and %q map to the same channel id %q", prev, h, id)
		}
		seen[id] = h
	}
	if got := channelIdFor("Short-Host", "ab12c"); got != "c_short_host_ab12c" {
		t.Errorf("short hostnames keep their readable form, got %q", got)
	}
}

func TestParseSubscriptionUpsertAllowsPipes(t *testing.T) {
	t.Parallel()

	sub := `{"clientId":"c1","channelId":"ch","subscriptions":["posts?filter=title='a|b'"],"updatedByChannelId":"x"}`
	for _, payload := range []string{
		sub + "|",                                // current format
		sub + `|{"id":"u1","password":"hash|x"}`, // older replica appended the auth record
		sub,                                      // no trailing separator
		" " + sub + "|",                          // leading space
	} {
		got, err := parseSubscriptionUpsert(payload)
		if err != nil {
			t.Fatalf("%q: %v", payload, err)
		}
		if got.ClientId != "c1" || got.UpdatedByChannelId != "x" {
			t.Fatalf("%q: decoded %+v", payload, got)
		}
		if len(got.Subscriptions) != 1 || got.Subscriptions[0] != "posts?filter=title='a|b'" {
			t.Fatalf("%q: subscription with a pipe lost: %+v", payload, got.Subscriptions)
		}
	}
	if _, err := parseSubscriptionUpsert("not json|"); err == nil {
		t.Fatal("expected an error for a broken payload")
	}
}
