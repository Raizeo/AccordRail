package migrations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed *.sql
var files embed.FS

// State describes the reconciliation state between an embedded migration and the database ledger.
type State string

const (
	StateApplied            State = "applied"
	StatePending            State = "pending"
	StateDrifted            State = "drifted"
	StateMissingEmbedded    State = "missing_embedded"
	StateUnrecordedChecksum State = "unrecorded_checksum"
)

// MigrationRecord reports the observed status of a single migration version.
type MigrationRecord struct {
	Version          string     `json:"version"`
	State            State      `json:"state"`
	AppliedAt        *time.Time `json:"applied_at,omitempty"`
	ExpectedChecksum string     `json:"expected_checksum,omitempty"`
	RecordedChecksum string     `json:"recorded_checksum,omitempty"`
}

type migrationFile struct {
	version  string
	body     []byte
	checksum string
}

type appliedMigration struct {
	version   string
	appliedAt time.Time
	checksum  *string
}

func listUpMigrations(fsys fs.FS) ([]string, error) {
	entries, err := fs.Glob(fsys, "*.up.sql")
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	sort.Strings(entries)
	return entries, nil
}

func normalizeLineEndings(data []byte) []byte {
	normalized := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	return normalized
}

func checksumBytes(data []byte) string {
	sum := sha256.Sum256(normalizeLineEndings(data))
	return hex.EncodeToString(sum[:])
}

func loadUpMigrations(fsys fs.FS) ([]migrationFile, error) {
	entries, err := listUpMigrations(fsys)
	if err != nil {
		return nil, err
	}
	loaded := make([]migrationFile, 0, len(entries))
	for _, name := range entries {
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		loaded = append(loaded, migrationFile{
			version:  name,
			body:     body,
			checksum: checksumBytes(body),
		})
	}
	return loaded, nil
}

func computeStatus(embedded []migrationFile, applied []appliedMigration) []MigrationRecord {
	embeddedByVersion := make(map[string]migrationFile, len(embedded))
	versions := make(map[string]struct{}, len(embedded)+len(applied))
	for _, m := range embedded {
		embeddedByVersion[m.version] = m
		versions[m.version] = struct{}{}
	}
	appliedByVersion := make(map[string]appliedMigration, len(applied))
	for _, a := range applied {
		appliedByVersion[a.version] = a
		versions[a.version] = struct{}{}
	}

	ordered := make([]string, 0, len(versions))
	for v := range versions {
		ordered = append(ordered, v)
	}
	sort.Strings(ordered)

	records := make([]MigrationRecord, 0, len(ordered))
	for _, version := range ordered {
		emb, hasEmb := embeddedByVersion[version]
		app, hasApp := appliedByVersion[version]

		rec := MigrationRecord{Version: version}
		if hasEmb {
			rec.ExpectedChecksum = emb.checksum
		}
		if hasApp {
			appliedAt := app.appliedAt.UTC()
			rec.AppliedAt = &appliedAt
			if app.checksum != nil {
				rec.RecordedChecksum = *app.checksum
			}
		}

		switch {
		case hasEmb && !hasApp:
			rec.State = StatePending
		case !hasEmb && hasApp:
			rec.State = StateMissingEmbedded
		case app.checksum == nil:
			rec.State = StateUnrecordedChecksum
		case *app.checksum != emb.checksum:
			rec.State = StateDrifted
		default:
			rec.State = StateApplied
		}
		records = append(records, rec)
	}
	return records
}

func validateRecords(records []MigrationRecord, requireLatest bool) error {
	var drifted []string
	var missing []string
	var pending []string

	for _, r := range records {
		switch r.State {
		case StateDrifted:
			drifted = append(drifted, fmt.Sprintf("%s (recorded=%s expected=%s)", r.Version, r.RecordedChecksum, r.ExpectedChecksum))
		case StateMissingEmbedded:
			missing = append(missing, r.Version)
		case StatePending:
			pending = append(pending, r.Version)
		}
	}

	var problems []string
	if len(drifted) > 0 {
		problems = append(problems, "drifted migrations: "+strings.Join(drifted, ", "))
	}
	if len(missing) > 0 {
		problems = append(problems, "missing embedded migrations: "+strings.Join(missing, ", "))
	}
	if requireLatest && len(pending) > 0 {
		problems = append(problems, "pending migrations: "+strings.Join(pending, ", "))
	}
	if len(problems) > 0 {
		return errors.New("migration verification failed: " + strings.Join(problems, "; "))
	}
	return nil
}

func ensureLedger(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS accordrail_schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now(), checksum text)`); err != nil {
		return fmt.Errorf("create migration ledger: %w", err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE accordrail_schema_migrations ADD COLUMN IF NOT EXISTS checksum text`); err != nil {
		return fmt.Errorf("ensure migration ledger checksum column: %w", err)
	}
	return nil
}

func readLedgerReadOnly(ctx context.Context, pool *pgxpool.Pool) ([]appliedMigration, error) {
	var tableExists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('accordrail_schema_migrations') IS NOT NULL`).Scan(&tableExists); err != nil {
		return nil, fmt.Errorf("check migration ledger existence: %w", err)
	}
	if !tableExists {
		return nil, nil
	}

	var hasChecksum bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_attribute
			WHERE attrelid = to_regclass('accordrail_schema_migrations')
				AND attname = 'checksum'
				AND NOT attisdropped
		)
	`).Scan(&hasChecksum)
	if err != nil {
		return nil, fmt.Errorf("inspect migration ledger schema: %w", err)
	}

	query := `SELECT version, applied_at, NULL::text FROM accordrail_schema_migrations ORDER BY version ASC`
	if hasChecksum {
		query = `SELECT version, applied_at, checksum FROM accordrail_schema_migrations ORDER BY version ASC`
	}

	rows, err := pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("read migration ledger: %w", err)
	}
	defer rows.Close()

	var applied []appliedMigration
	for rows.Next() {
		var row appliedMigration
		if err := rows.Scan(&row.version, &row.appliedAt, &row.checksum); err != nil {
			return nil, fmt.Errorf("scan migration ledger row: %w", err)
		}
		applied = append(applied, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate migration ledger: %w", err)
	}
	return applied, nil
}

func downMigrationName(upName string) (string, error) {
	if !strings.HasSuffix(upName, ".up.sql") {
		return "", fmt.Errorf("invalid up migration filename %q", upName)
	}
	return strings.TrimSuffix(upName, ".up.sql") + ".down.sql", nil
}

type migrationStage int

const (
	migrationAfterExec migrationStage = iota + 1
	migrationAfterLedger
)

// Status inspects embedded migrations and the database ledger without performing any writes.
func Status(ctx context.Context, pool *pgxpool.Pool) ([]MigrationRecord, error) {
	return status(ctx, pool, files)
}

func status(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) ([]MigrationRecord, error) {
	embedded, err := loadUpMigrations(fsys)
	if err != nil {
		return nil, err
	}
	applied, err := readLedgerReadOnly(ctx, pool)
	if err != nil {
		return nil, err
	}
	return computeStatus(embedded, applied), nil
}

// Verify performs a read-only checksum check against embedded migrations.
// It returns an error when any applied migration is drifted, missing from the embedded set,
// or (when requireLatest is true) when pending migrations remain.
func Verify(ctx context.Context, pool *pgxpool.Pool, requireLatest bool) ([]MigrationRecord, error) {
	return verify(ctx, pool, files, requireLatest)
}

func verify(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, requireLatest bool) ([]MigrationRecord, error) {
	records, err := status(ctx, pool, fsys)
	if err != nil {
		return nil, err
	}
	if err := validateRecords(records, requireLatest); err != nil {
		return records, err
	}
	return records, nil
}

// BackfillChecksums populates NULL checksums for pre-existing migration ledger rows.
// It returns the number of rows updated.
func BackfillChecksums(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	return backfillChecksums(ctx, pool, files)
}

func backfillChecksums(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) (int, error) {
	if err := ensureLedger(ctx, pool); err != nil {
		return 0, err
	}
	embedded, err := loadUpMigrations(fsys)
	if err != nil {
		return 0, err
	}
	checksumByVersion := make(map[string]string, len(embedded))
	for _, m := range embedded {
		checksumByVersion[m.version] = m.checksum
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin checksum backfill: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT version FROM accordrail_schema_migrations WHERE checksum IS NULL ORDER BY version ASC`)
	if err != nil {
		_ = tx.Rollback(ctx)
		return 0, fmt.Errorf("list migrations missing checksum: %w", err)
	}
	var versions []string
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			rows.Close()
			_ = tx.Rollback(ctx)
			return 0, fmt.Errorf("scan migration missing checksum: %w", err)
		}
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		_ = tx.Rollback(ctx)
		return 0, fmt.Errorf("iterate migrations missing checksum: %w", err)
	}
	rows.Close()

	var missing []string
	for _, version := range versions {
		if _, ok := checksumByVersion[version]; !ok {
			missing = append(missing, version)
		}
	}
	if len(missing) > 0 {
		_ = tx.Rollback(ctx)
		return 0, fmt.Errorf("cannot backfill checksums; missing embedded migrations: %s", strings.Join(missing, ", "))
	}

	updated := 0
	for _, version := range versions {
		tag, err := tx.Exec(ctx, `UPDATE accordrail_schema_migrations SET checksum = $1 WHERE version = $2 AND checksum IS NULL`, checksumByVersion[version], version)
		if err != nil {
			_ = tx.Rollback(ctx)
			return 0, fmt.Errorf("backfill checksum for %s: %w", version, err)
		}
		updated += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit checksum backfill: %w", err)
	}
	return updated, nil
}

// Up verifies already-applied migration checksums, then applies each unapplied,
// ordered SQL migration in its own transaction while recording its SHA-256 checksum.
// Files that start with "-- accordrail:no-transaction" run outside a transaction instead.
func Up(ctx context.Context, pool *pgxpool.Pool) error {
	return up(ctx, pool, files, nil)
}

func up(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, hook func(migrationStage, string) error) error {
	embedded, err := loadUpMigrations(fsys)
	if err != nil {
		return err
	}
	// Check every file first, so a mistake in a later one stops the run before any SQL.
	noTransaction := make(map[string]bool, len(embedded))
	for _, m := range embedded {
		directives, err := parseMigrationDirectives(m.body)
		if err != nil {
			return fmt.Errorf("migration %s: %w", m.version, err)
		}
		noTransaction[m.version] = directives.noTransaction
	}
	if err := ensureLedger(ctx, pool); err != nil {
		return err
	}
	applied, err := readLedgerReadOnly(ctx, pool)
	if err != nil {
		return err
	}
	if err := validateRecords(computeStatus(embedded, applied), false); err != nil {
		return err
	}
	for _, m := range embedded {
		if noTransaction[m.version] {
			if err := upOutsideTransaction(ctx, pool, m, hook); err != nil {
				return fmt.Errorf("apply migration %s: %w", m.version, err)
			}
			continue
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", m.version, err)
		}
		var isApplied bool
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accordrail_schema_migrations WHERE version = $1)`, m.version).Scan(&isApplied)
		if err == nil && !isApplied {
			_, err = tx.Exec(ctx, string(m.body), pgx.QueryExecModeSimpleProtocol)
		}
		if err == nil && !isApplied && hook != nil {
			err = hook(migrationAfterExec, m.version)
		}
		if err == nil && !isApplied {
			_, err = tx.Exec(ctx, `INSERT INTO accordrail_schema_migrations (version, checksum) VALUES ($1, $2)`, m.version, m.checksum)
		}
		if err == nil && !isApplied && hook != nil {
			err = hook(migrationAfterLedger, m.version)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply migration %s: %w", m.version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", m.version, err)
		}
	}
	return nil
}

// Down executes the most recently applied migration's matching .down.sql file.
// It refuses to proceed when the migration does not provide a rollback.
func Down(ctx context.Context, pool *pgxpool.Pool) error {
	return down(ctx, pool, files, nil)
}

func down(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, hook func(migrationStage, string) error) error {
	var version string
	err := pool.QueryRow(ctx, `SELECT version FROM accordrail_schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&version)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("no applied migrations to roll back")
		}
		return fmt.Errorf("find latest migration: %w", err)
	}
	downName, err := downMigrationName(version)
	if err != nil {
		return err
	}
	body, err := fs.ReadFile(fsys, downName)
	if err != nil {
		return fmt.Errorf("migration %s has no down migration: %w", version, err)
	}
	directives, err := parseMigrationDirectives(body)
	if err != nil {
		return fmt.Errorf("migration %s: %w", downName, err)
	}
	if directives.noTransaction {
		if err := downOutsideTransaction(ctx, pool, version, body, hook); err != nil {
			return fmt.Errorf("rollback migration %s: %w", version, err)
		}
		return nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin rollback %s: %w", version, err)
	}
	if _, err := tx.Exec(ctx, string(body), pgx.QueryExecModeSimpleProtocol); err != nil {
		_ = tx.Rollback(ctx)
		return fmt.Errorf("rollback migration %s: %w", version, err)
	}
	if hook != nil {
		if err := hook(migrationAfterExec, version); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("rollback migration %s: %w", version, err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM accordrail_schema_migrations WHERE version = $1`, version); err != nil {
		_ = tx.Rollback(ctx)
		return fmt.Errorf("remove migration record %s: %w", version, err)
	}
	if hook != nil {
		if err := hook(migrationAfterLedger, version); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("rollback migration %s: %w", version, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit rollback %s: %w", version, err)
	}
	return nil
}
