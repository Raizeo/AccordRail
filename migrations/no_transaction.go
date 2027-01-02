package migrations

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FindInvalidIndexes lists the indexes in the current schema that PostgreSQL marks invalid,
// which is what a failed CREATE INDEX CONCURRENTLY leaves behind.
func FindInvalidIndexes(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT c.relname::text
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT i.indisvalid AND n.nspname = current_schema()
		ORDER BY c.relname
	`)
	if err != nil {
		return nil, fmt.Errorf("find invalid indexes: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("find invalid indexes: %w", err)
	}
	return names, nil
}

// lookupIndex finds the index in the schema of its table, where PostgreSQL creates it.
func lookupIndex(ctx context.Context, conn *pgxpool.Conn, index concurrentIndex) (schema string, valid, found bool, err error) {
	err = conn.QueryRow(ctx, `
		SELECT n.nspname::text, i.indisvalid
		FROM pg_class t
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_class c ON c.relnamespace = t.relnamespace AND c.relname = $2
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE t.oid = to_regclass($1)
	`, index.table, index.name).Scan(&schema, &valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("inspect index %s: %w", index.name, err)
	}
	return schema, valid, true, nil
}

// execOutsideTransaction runs one statement in autocommit mode. For CREATE INDEX CONCURRENTLY
// it first drops an invalid index of that name, which IF NOT EXISTS would otherwise keep.
func execOutsideTransaction(ctx context.Context, conn *pgxpool.Conn, statement string) error {
	index, concurrent, err := parseConcurrentIndex(statement)
	if err != nil {
		return err
	}
	if concurrent {
		schema, valid, found, err := lookupIndex(ctx, conn, index)
		if err != nil {
			return err
		}
		if found && !valid {
			drop := "DROP INDEX CONCURRENTLY IF EXISTS " + pgx.Identifier{schema, index.name}.Sanitize()
			if _, err := conn.Exec(ctx, drop, pgx.QueryExecModeSimpleProtocol); err != nil {
				return fmt.Errorf("drop invalid index %s: %w", index.name, err)
			}
		}
	}
	if _, err := conn.Exec(ctx, statement, pgx.QueryExecModeSimpleProtocol); err != nil {
		return err
	}
	if conn.Conn().PgConn().TxStatus() != 'I' {
		return errors.New("a no-transaction migration must not open a transaction")
	}
	if concurrent {
		_, valid, found, err := lookupIndex(ctx, conn, index)
		if err != nil {
			return err
		}
		if !found || !valid {
			return fmt.Errorf("index %s is not valid after it was built", index.name)
		}
	}
	return nil
}

// runOutsideTransaction runs a migration statement by statement on one connection, then
// updates the ledger. A failure leaves the ledger alone, so the next run starts the file again.
func runOutsideTransaction(ctx context.Context, conn *pgxpool.Conn, version string, body []byte, hook func(migrationStage, string) error, updateLedger func() error) error {
	for i, statement := range splitSQLStatements(string(body)) {
		if err := execOutsideTransaction(ctx, conn, statement); err != nil {
			return fmt.Errorf("statement %d: %w", i+1, err)
		}
	}
	if hook != nil {
		if err := hook(migrationAfterExec, version); err != nil {
			return err
		}
	}
	if err := updateLedger(); err != nil {
		return err
	}
	if hook != nil {
		return hook(migrationAfterLedger, version)
	}
	return nil
}

// acquireDedicated returns a connection that is closed on release, so that a SET in a
// migration does not reach later users of the pool.
func acquireDedicated(ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Conn, func(), error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("acquire migration connection: %w", err)
	}
	return conn, func() {
		_ = conn.Conn().Close(ctx)
		conn.Release()
	}, nil
}

func upOutsideTransaction(ctx context.Context, pool *pgxpool.Pool, m migrationFile, hook func(migrationStage, string) error) error {
	conn, release, err := acquireDedicated(ctx, pool)
	if err != nil {
		return err
	}
	defer release()

	var isApplied bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accordrail_schema_migrations WHERE version = $1)`, m.version).Scan(&isApplied); err != nil {
		return err
	}
	if isApplied {
		return nil
	}
	return runOutsideTransaction(ctx, conn, m.version, m.body, hook, func() error {
		_, err := conn.Exec(ctx, `INSERT INTO accordrail_schema_migrations (version, checksum) VALUES ($1, $2)`, m.version, m.checksum)
		return err
	})
}

func downOutsideTransaction(ctx context.Context, pool *pgxpool.Pool, version string, body []byte, hook func(migrationStage, string) error) error {
	conn, release, err := acquireDedicated(ctx, pool)
	if err != nil {
		return err
	}
	defer release()

	return runOutsideTransaction(ctx, conn, version, body, hook, func() error {
		if _, err := conn.Exec(ctx, `DELETE FROM accordrail_schema_migrations WHERE version = $1`, version); err != nil {
			return fmt.Errorf("remove migration record: %w", err)
		}
		return nil
	})
}
