package database

import (
	"database/sql"
	"os"
	"testing"

	_ "github.com/lib/pq"
)

// TestMigrationReleasesLock: the lock must be free once a migration is done, or the next version
// of the server waits for it at startup, before it opens its port.
// Run: TEST_DATABASE_URL=postgres://... go test ./internal/database -v
func TestMigrationReleasesLock(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	open := func() *sql.DB {
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	running, next := open(), open() // the old server keeps its connections open

	for name, migration := range map[string]string{"succeeds": `SELECT 1`, "fails": `SELECT 1/0`} {
		if err := executeMigration(running, migration); (err != nil) != (name == "fails") {
			t.Fatalf("migration that %s: %v", name, err)
		}
		var free bool
		if err := next.QueryRow(`SELECT pg_try_advisory_xact_lock($1)`, migrationAdvisoryLockID).Scan(&free); err != nil {
			t.Fatal(err)
		}
		if !free {
			t.Errorf("the lock is still held after a migration that %s", name)
		}
	}
}
