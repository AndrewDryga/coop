package session

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A new store gets exactly one valid store identity, and no two stores share one.
func TestNewStoreGetsItsOwnIdentity(t *testing.T) {
	ids := map[string]bool{}
	for range 2 {
		root := filepath.Join(t.TempDir(), "state")
		createStore(t, root)
		db, err := sql.Open("sqlite", "file:"+filepath.Join(root, databaseName))
		if err != nil {
			t.Fatal(err)
		}
		var rows, slot int
		var id string
		err = db.QueryRow(`SELECT COUNT(*), MIN(slot), MIN(id) FROM store_identity`).Scan(&rows, &slot, &id)
		db.Close()
		if err != nil || rows != 1 || slot != 1 || !validStoreID(id) {
			t.Fatalf("store identity = %d rows, slot %d, id %q, %v; want one valid row in slot 1", rows, slot, id, err)
		}
		ids[id] = true
	}
	if len(ids) != 2 {
		t.Fatal("two new stores got the same identity")
	}
}

// A store at any schema below the current one is refused in one plain sentence that names the
// database and both versions, and Open changes nothing on disk.
func TestOpenRefusesEveryOlderSchemaAndLeavesTheStoreAlone(t *testing.T) {
	for version := 1; version < SchemaVersion; version++ {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "state")
			stoppedStoreAtSchema(t, root, version)
			path := filepath.Join(root, databaseName)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			want := fmt.Sprintf("the session database %s has schema %d, and this coop build reads only schema %d",
				path, version, SchemaVersion)
			if store, err := Open(root); err == nil || err.Error() != want {
				if store != nil {
					store.Close()
				}
				t.Fatalf("Open = %v, want %q", err, want)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("the refusal changed the database: %v", err)
			}
			if _, err := os.Lstat(path + "-wal"); err == nil {
				t.Fatal("the refusal left a write-ahead log behind")
			}
			if got := immutableUserVersion(t, path); got != version {
				t.Fatalf("user_version after the refusal = %d, want unchanged %d", got, version)
			}
		})
	}
}

// migrate() builds the whole schema in one transaction and only sets user_version at the very
// end, so a failure partway through must roll back everything, including the version pragma —
// otherwise a retried Open would find half a schema and take it for a store.
func TestFailedMigrationRollsBackAndLeavesUserVersionUntouched(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, databaseName)
	// Sabotage the last table currentSchema creates, so its CREATE TABLE fails after every other
	// table was made in the same transaction: a deterministic, real SQL failure partway through
	// migrate(), without touching production code to inject one.
	execAndClose(t, path, `CREATE TABLE session_owner_bindings (stray INTEGER)`)

	if _, err := Open(root); err == nil {
		t.Fatal("Open succeeded despite a broken schema step")
	} else if !strings.Contains(err.Error(), fmt.Sprintf("create session schema %d", SchemaVersion)) {
		t.Fatalf("migration failure = %v, want a schema creation error", err)
	}

	// Open closes the handle and releases the lock on any error, so the file is safe to
	// inspect directly.
	verify, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer verify.Close()
	var version, tables int
	if err := verify.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 0 {
		t.Fatalf("user_version after failed migration = %d, want unchanged 0", version)
	}
	if err := verify.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 1 {
		t.Fatalf("tables after failed migration = %d, want only the stray one", tables)
	}
}

// migrate() also has to refuse to run backwards: a database stamped with a schema version newer
// than this binary knows about (an older binary opening a newer daemon's state) must fail
// outright rather than silently truncating data it doesn't understand.
func TestOpenRejectsNewerSchemaVersion(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, databaseName)
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("session schema %d is newer than this coop build supports (%d)", SchemaVersion+1, SchemaVersion)
	if _, err := Open(root); err == nil || err.Error() != want {
		t.Fatalf("newer schema version error = %v, want %q", err, want)
	}
}
