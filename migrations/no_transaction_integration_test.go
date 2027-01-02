package migrations

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"
)

func migrationFS(contents map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, body := range contents {
		fsys[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return fsys
}

func execAll(ctx context.Context, t *testing.T, pool *pgxpool.Pool, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("exec %q: %v", statement, err)
		}
	}
}

func assertInvalidIndexes(ctx context.Context, t *testing.T, pool *pgxpool.Pool, want ...string) {
	t.Helper()
	got, err := FindInvalidIndexes(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("FindInvalidIndexes() = %v, want %v", got, want)
	}
}

func assertLedger(ctx context.Context, t *testing.T, pool *pgxpool.Pool, want ...string) {
	t.Helper()
	if got := ledgerVersions(ctx, t, pool); !slices.Equal(got, want) {
		t.Fatalf("ledger = %v, want %v", got, want)
	}
}

const (
	usersUp  = "CREATE TABLE users (id int PRIMARY KEY, email text);"
	emailUp  = "-- accordrail:no-transaction\nCREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS users_email ON users (email);\n"
	emailDwn = "-- accordrail:no-transaction\nDROP INDEX CONCURRENTLY IF EXISTS users_email;\n"
)

func usersFS() fstest.MapFS {
	return migrationFS(map[string]string{
		"0001_users.up.sql":   usersUp,
		"0001_users.down.sql": "DROP TABLE users;",
		"0002_email.up.sql":   emailUp,
		"0002_email.down.sql": emailDwn,
	})
}

func TestConcurrentIndexUpAndDown(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()
	fsys := usersFS()

	for range 2 {
		if err := up(ctx, pool, fsys, nil); err != nil {
			t.Fatalf("up() error = %v", err)
		}
	}
	assertLedger(ctx, t, pool, "0001_users.up.sql", "0002_email.up.sql")
	assertInvalidIndexes(ctx, t, pool)
	if !objectExists(ctx, t, pool, "users_email") {
		t.Fatal("expected users_email to exist")
	}
	if _, err := verify(ctx, pool, fsys, true); err != nil {
		t.Fatalf("verify() error = %v, want a recorded checksum", err)
	}

	if err := down(ctx, pool, fsys, nil); err != nil {
		t.Fatalf("down() error = %v", err)
	}
	assertLedger(ctx, t, pool, "0001_users.up.sql")
	if objectExists(ctx, t, pool, "users_email") {
		t.Fatal("expected users_email to be dropped")
	}
}

func TestFailedConcurrentIndexRecoversOnRetry(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()
	fsys := usersFS()

	execAll(ctx, t, pool, usersUp, "INSERT INTO users VALUES (1, 'a@example.com'), (2, 'a@example.com')")
	fsys["0001_users.up.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;")}

	// The second try also has to drop what the first one left.
	for range 2 {
		if err := up(ctx, pool, fsys, nil); err == nil {
			t.Fatal("up() error = nil, want a duplicate key error")
		}
		assertLedger(ctx, t, pool, "0001_users.up.sql")
		assertInvalidIndexes(ctx, t, pool, "users_email")
	}

	execAll(ctx, t, pool, "DELETE FROM users WHERE id = 2")
	if err := up(ctx, pool, fsys, nil); err != nil {
		t.Fatalf("up() after cleanup error = %v", err)
	}
	assertLedger(ctx, t, pool, "0001_users.up.sql", "0002_email.up.sql")
	assertInvalidIndexes(ctx, t, pool)
	if _, err := pool.Exec(ctx, "INSERT INTO users VALUES (3, 'a@example.com')"); err == nil {
		t.Fatal("expected the rebuilt index to enforce uniqueness")
	}
}

func TestConcurrentIndexInTheSchemaOfItsTable(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()

	var schema string
	if err := pool.QueryRow(ctx, "SELECT current_schema() || '_other'").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	// The name can be cut off at 63 bytes, so ask PostgreSQL for the one it keeps.
	if err := pool.QueryRow(ctx, "SELECT right($1, 40)", schema).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	quoted := `"` + schema + `"`
	execAll(ctx, t, pool,
		"CREATE SCHEMA "+quoted,
		"CREATE TABLE "+quoted+`."Users" (email text)`,
		"INSERT INTO "+quoted+`."Users" VALUES ('a'), ('a')`)
	t.Cleanup(func() { execAll(context.Background(), t, pool, "DROP SCHEMA "+quoted+" CASCADE") })

	fsys := migrationFS(map[string]string{
		"0001_email.up.sql": "-- accordrail:no-transaction\nCREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS \"Email\" ON " + quoted + `."Users" (email);`,
	})
	if err := up(ctx, pool, fsys, nil); err == nil {
		t.Fatal("up() error = nil, want a duplicate key error")
	}
	// FindInvalidIndexes only covers the current schema.
	assertInvalidIndexes(ctx, t, pool)

	execAll(ctx, t, pool, "TRUNCATE "+quoted+`."Users"`)
	if err := up(ctx, pool, fsys, nil); err != nil {
		t.Fatalf("up() after cleanup error = %v", err)
	}
	assertLedger(ctx, t, pool, "0001_email.up.sql")
}

func TestUnknownDirectiveStopsBeforeAnySQL(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()

	err := up(ctx, pool, migrationFS(map[string]string{
		"0001_users.up.sql": usersUp,
		"0002_email.up.sql": "-- accordrail:no_tx\nSELECT 1;",
	}), nil)
	if err == nil || !strings.Contains(err.Error(), "0002_email.up.sql") || !strings.Contains(err.Error(), "no_tx") {
		t.Fatalf("up() error = %v, want the file and the directive named", err)
	}
	for _, name := range []string{"users", "accordrail_schema_migrations"} {
		if objectExists(ctx, t, pool, name) {
			t.Fatalf("expected %s not to be created", name)
		}
	}
}

func TestUnknownDirectiveInDownKeepsTheMigration(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()
	fsys := migrationFS(map[string]string{
		"0001_users.up.sql":   usersUp,
		"0001_users.down.sql": "-- accordrail:no-tx\nDROP TABLE users;",
	})
	if err := up(ctx, pool, fsys, nil); err != nil {
		t.Fatal(err)
	}
	if err := down(ctx, pool, fsys, nil); err == nil || !strings.Contains(err.Error(), "0001_users.down.sql") {
		t.Fatalf("down() error = %v, want the down file named", err)
	}
	assertLedger(ctx, t, pool, "0001_users.up.sql")
	if !objectExists(ctx, t, pool, "users") {
		t.Fatal("expected users to remain")
	}
}

func TestNoTransactionStopsBeforeTheLedger(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()
	fsys := usersFS()
	sentinel := errors.New("failpoint")
	failAt := func(version string) func(migrationStage, string) error {
		return func(stage migrationStage, v string) error {
			if stage == migrationAfterExec && v == version {
				return sentinel
			}
			return nil
		}
	}

	if err := up(ctx, pool, fsys, failAt("0002_email.up.sql")); !errors.Is(err, sentinel) {
		t.Fatalf("up() error = %v, want %v", err, sentinel)
	}
	assertLedger(ctx, t, pool, "0001_users.up.sql")
	if err := up(ctx, pool, fsys, nil); err != nil {
		t.Fatalf("second up() error = %v", err)
	}

	if err := down(ctx, pool, fsys, failAt("0002_email.up.sql")); !errors.Is(err, sentinel) {
		t.Fatalf("down() error = %v, want %v", err, sentinel)
	}
	assertLedger(ctx, t, pool, "0001_users.up.sql", "0002_email.up.sql")
	if err := down(ctx, pool, fsys, nil); err != nil {
		t.Fatalf("second down() error = %v", err)
	}
	assertLedger(ctx, t, pool, "0001_users.up.sql")
}

func TestNoTransactionRejectsAnOpenTransaction(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()

	err := up(ctx, pool, migrationFS(map[string]string{
		"0001_users.up.sql": "-- accordrail:no-transaction\nBEGIN;\n" + usersUp + "\nCOMMIT;",
	}), nil)
	if err == nil || !strings.Contains(err.Error(), "must not open a transaction") {
		t.Fatalf("up() error = %v, want the open transaction rejected", err)
	}
	assertLedger(ctx, t, pool)
	if objectExists(ctx, t, pool, "users") {
		t.Fatal("expected users not to be created")
	}
}

func TestNoTransactionSettingsStayOutOfThePool(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()

	if err := up(ctx, pool, migrationFS(map[string]string{
		"0001_setting.up.sql": "-- accordrail:no-transaction\nSET lock_timeout = '4321ms';",
	}), nil); err != nil {
		t.Fatal(err)
	}
	for _, conn := range pool.AcquireAllIdle(ctx) {
		var timeout string
		err := conn.QueryRow(ctx, "SHOW lock_timeout").Scan(&timeout)
		conn.Release()
		if err != nil {
			t.Fatal(err)
		}
		if timeout == "4321ms" {
			t.Fatal("the migration's lock_timeout is still set on a pooled connection")
		}
	}
}

func TestOrdinaryMigrationStillRollsBackWhole(t *testing.T) {
	t.Parallel()
	pool := openIsolatedMigrationPool(t)
	ctx := context.Background()

	if err := up(ctx, pool, migrationFS(map[string]string{
		"0001_users.up.sql": usersUp + " CREATE INDEX users_email ON users (email); SELECT 1 / 0;",
	}), nil); err == nil {
		t.Fatal("up() error = nil, want the last statement to fail")
	}
	assertLedger(ctx, t, pool)
	if objectExists(ctx, t, pool, "users") {
		t.Fatal("expected users to be rolled back")
	}
}
