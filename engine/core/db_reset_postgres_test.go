package core_test

import (
	"sync"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

// a wrapper that embeds the App interface, like *pocketbase.PocketBase
type wrappedApp struct{ core.App }

func TestResetIdleDBConnectionsKeepsTheIdleLimit(t *testing.T) {
	t.Parallel()

	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	db, ok := app.ConcurrentDB().(*dbx.DB)
	if !ok {
		t.Fatal("expected a *dbx.DB")
	}
	if !core.IsPostgresApp(wrappedApp{app}) {
		t.Fatal("IsPostgresApp must see through a wrapper")
	}

	busy := func() {
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = db.NewQuery("select pg_sleep(0.1)").Execute()
			}()
		}
		wg.Wait()
	}

	busy()
	core.ResetIdleDBConnections(wrappedApp{app})
	if idle := db.DB().Stats().Idle; idle != 0 {
		t.Fatalf("expected the idle connections to be closed, %d left", idle)
	}
	busy()
	if idle := db.DB().Stats().Idle; idle < 2 {
		t.Fatalf("expected the configured idle limit to be restored, only %d idle connections kept", idle)
	}
}
