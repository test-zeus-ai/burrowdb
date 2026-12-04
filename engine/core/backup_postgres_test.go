package core_test

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

func TestPostgresBackupRestoreRoundTrip(t *testing.T) {
	if os.Getenv("BURROW_PG_DUMP") == "" {
		if _, err := exec.LookPath("pg_dump"); err != nil {
			t.Skip("pg_dump is not installed and BURROW_PG_DUMP is not set")
		}
	}
	app, _ := tests.NewTestApp()
	defer app.Cleanup()

	col, err := app.FindCollectionByNameOrId("demo1")
	if err != nil {
		t.Fatal(err)
	}
	kept := core.NewRecord(col)
	kept.Set("text", "kept-by-backup")
	if err := app.Save(kept); err != nil {
		t.Fatal(err)
	}

	if err := app.CreateBackup(context.Background(), "roundtrip.zip"); err != nil {
		t.Fatalf("create backup: %v", err)
	}

	// changes after the backup: delete the record and add a collection
	if err := app.Delete(kept); err != nil {
		t.Fatal(err)
	}
	extra := core.NewBaseCollection("after_backup")
	if err := app.Save(extra); err != nil {
		t.Fatal(err)
	}

	if err := app.RestoreBackup(context.Background(), "roundtrip.zip"); err != nil {
		t.Fatalf("restore backup: %v", err)
	}

	got, err := app.FindRecordById("demo1", kept.Id)
	if err != nil {
		t.Fatalf("record deleted after the backup was not restored: %v", err)
	}
	if got.GetString("text") != "kept-by-backup" {
		t.Fatalf("restored record text = %q", got.GetString("text"))
	}
	if _, err := app.FindCollectionByNameOrId("after_backup"); err == nil {
		t.Fatal("collection created after the backup is still cached after the restore")
	}
}
