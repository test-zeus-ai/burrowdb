package apis_test

import (
	"fmt"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

// A replica that starts, or whose LISTEN comes back, loads the remote clients with their auth records in a few queries.
func TestARefreshLoadsRemoteClientsInBatches(t *testing.T) {
	w := newBridgeWorld(t)
	users, err := w.a.app.FindAllRecords("users")
	if err != nil || len(users) < 2 {
		t.Fatalf("expected users: %d %v", len(users), err)
	}
	usersId := users[0].Collection().Id

	const n = 600
	insert := func(id, collectionRef, recordRef string) {
		t.Helper()
		if _, err := w.a.app.DB().NewQuery(`
			INSERT INTO "_realtimeClients" ("clientId", "channelId", "subscriptions", "authCollectionRef", "authRecordRef")
			VALUES ({:id}, 'c_gone', ARRAY['items/*'], {:col}, {:rec})
		`).Bind(dbx.Params{"id": id, "col": collectionRef, "rec": recordRef}).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		insert(fmt.Sprintf("user%d", i), usersId, users[i%2].Id)
	}
	insert("guest", "", "")
	insert("deleted_user", usersId, "missing")
	insert("deleted_collection", "missing", "missing")

	log := recordQueries(t, w.b.app, `FROM "users"`)
	apis.RefreshSubscriptionsForTest(w.b.app)
	if got := len(log.take()); got > 5 {
		t.Errorf("expected a few auth record queries for %d clients, got %d", n, got)
	}

	broker := w.b.app.SubscriptionsBroker()
	authOf := func(id string) *core.Record {
		t.Helper()
		c, err := broker.ClientById(id)
		if err != nil {
			t.Fatal(err)
		}
		if !c.HasSubscription("items/*") {
			t.Fatalf("%s lost its subscription", id)
		}
		r, _ := c.Get(apis.RealtimeClientAuthKey).(*core.Record)
		return r
	}
	for i := range n {
		if r := authOf(fmt.Sprintf("user%d", i)); r == nil || r.Id != users[i%2].Id {
			t.Fatalf("client %d has the wrong auth record: %v", i, r)
		}
	}
	for _, id := range []string{"guest", "deleted_user", "deleted_collection"} {
		if r := authOf(id); r != nil {
			t.Errorf("%s must be anonymous, got %s", id, r.Id)
		}
	}

	// clients that left the table are removed
	if _, err := w.a.app.DB().NewQuery(`DELETE FROM "_realtimeClients" WHERE "clientId" = 'user0'`).Execute(); err != nil {
		t.Fatal(err)
	}
	apis.RefreshSubscriptionsForTest(w.b.app)
	if _, err := broker.ClientById("user0"); err == nil {
		t.Error("a client that is gone is still registered")
	}
}
