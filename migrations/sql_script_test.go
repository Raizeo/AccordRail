package migrations

import (
	"slices"
	"strings"
	"testing"
)

func TestParseMigrationDirectives(t *testing.T) {
	tests := map[string]struct {
		body          string
		noTransaction bool
	}{
		"no directive":              {"CREATE TABLE a (id int);", false},
		"first line":                {"-- accordrail:no-transaction\nSELECT 1;", true},
		"blank lines before":        {"\n  \n-- accordrail:no-transaction\nSELECT 1;", true},
		"comment before":            {"-- Build the index online.\n-- accordrail:no-transaction\nSELECT 1;", true},
		"byte order mark":           {"\ufeff-- accordrail:no-transaction\nSELECT 1;", true},
		"CRLF":                      {"-- accordrail:no-transaction\r\nSELECT 1;\r\n", true},
		"trailing spaces":           {"-- accordrail:no-transaction  \nSELECT 1;", true},
		"name in an ordinary note":  {"-- See the accordrail docs.\nSELECT 1;", false},
		"name inside a longer line": {"SELECT 1; -- accordrail:no-tx", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseMigrationDirectives([]byte(tt.body))
			if err != nil {
				t.Fatalf("parseMigrationDirectives() error = %v", err)
			}
			if got.noTransaction != tt.noTransaction {
				t.Fatalf("noTransaction = %v, want %v", got.noTransaction, tt.noTransaction)
			}
		})
	}
}

func TestParseMigrationDirectivesRejectsMistakes(t *testing.T) {
	tests := map[string]struct{ body, want string }{
		"short name":        {"-- accordrail:no-tx\nSELECT 1;", `unknown directive "-- accordrail:no-tx"`},
		"underscore":        {"-- accordrail:no_tx\nSELECT 1;", "unknown directive"},
		"empty":             {"-- accordrail:\nSELECT 1;", "unknown directive"},
		"upper case":        {"-- AccordRail:No-Transaction\nSELECT 1;", "unknown directive"},
		"extra word":        {"-- accordrail:no-transaction please\nSELECT 1;", "unknown directive"},
		"second is unknown": {"-- accordrail:no-transaction\n-- accordrail:fast\nSELECT 1;", "line 2"},
		"after a statement": {"SELECT 1;\n-- accordrail:no-transaction\n", "before the first statement"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := parseMigrationDirectives([]byte(tt.body))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseMigrationDirectives() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestEmbeddedMigrationDirectivesAreValid(t *testing.T) {
	ups, err := loadUpMigrations(files)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ups {
		down, err := downMigrationName(m.version)
		if err != nil {
			t.Fatal(err)
		}
		body, err := files.ReadFile(down)
		if err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string][]byte{m.version: m.body, down: body} {
			if _, err := parseMigrationDirectives(body); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

func TestSplitSQLStatements(t *testing.T) {
	tests := map[string]struct {
		sql  string
		want []string
	}{
		"empty":                  {" \n ", nil},
		"only comments":          {"-- a;\n/* b; */", nil},
		"two statements":         {"SELECT 1;\nSELECT 2;\n", []string{"SELECT 1", "SELECT 2"}},
		"no last semicolon":      {"SELECT 1; SELECT 2", []string{"SELECT 1", "SELECT 2"}},
		"empty statements":       {";;SELECT 1;;", []string{"SELECT 1"}},
		"line comment":           {"SELECT 1 -- not; here\n, 2; SELECT 3", []string{"SELECT 1 -- not; here\n, 2", "SELECT 3"}},
		"block comment":          {"SELECT /* a; b */ 1; SELECT 2", []string{"SELECT /* a; b */ 1", "SELECT 2"}},
		"nested block comment":   {"SELECT /* a /* b; */ c; */ 1; SELECT 2", []string{"SELECT /* a /* b; */ c; */ 1", "SELECT 2"}},
		"string":                 {"SELECT 'a;b'; SELECT 2", []string{"SELECT 'a;b'", "SELECT 2"}},
		"quote in a string":      {"SELECT 'it''s;'; SELECT 2", []string{"SELECT 'it''s;'", "SELECT 2"}},
		"plain backslash":        {`SELECT 'a\'; SELECT 2`, []string{`SELECT 'a\'`, "SELECT 2"}},
		"escape string":          {`SELECT E'a\';b'; SELECT 2`, []string{`SELECT E'a\';b'`, "SELECT 2"}},
		"comment in a string":    {"SELECT '--'; SELECT '/*'; SELECT 3", []string{"SELECT '--'", "SELECT '/*'", "SELECT 3"}},
		"quoted identifier":      {`SELECT 1 AS "a;""b"; SELECT 2`, []string{`SELECT 1 AS "a;""b"`, "SELECT 2"}},
		"dollar quotes":          {"DO $$ BEGIN PERFORM 1; END $$; SELECT 2", []string{"DO $$ BEGIN PERFORM 1; END $$", "SELECT 2"}},
		"tagged dollar quotes":   {"DO $fn$ SELECT $$;$$; $fn$; SELECT 2", []string{"DO $fn$ SELECT $$;$$; $fn$", "SELECT 2"}},
		"dollar in identifier":   {"SELECT a$b$; SELECT b$b$", []string{"SELECT a$b$", "SELECT b$b$"}},
		"parameter is not a tag": {"SELECT $1; SELECT $1", []string{"SELECT $1", "SELECT $1"}},
		"unterminated string":    {"SELECT 'a; SELECT 2", []string{"SELECT 'a; SELECT 2"}},
		"byte order mark":        {"\ufeffSELECT 1;", []string{"SELECT 1"}},
		"non-ASCII text":         {"SELECT 'é;'; SELECT 'à'", []string{"SELECT 'é;'", "SELECT 'à'"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := splitSQLStatements(tt.sql); !slices.Equal(got, tt.want) {
				t.Fatalf("splitSQLStatements() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseConcurrentIndex(t *testing.T) {
	tests := map[string]struct {
		sql         string
		name, table string
	}{
		"plain":            {"CREATE INDEX CONCURRENTLY idx ON t (a)", "idx", "t"},
		"unique":           {"CREATE UNIQUE INDEX CONCURRENTLY idx ON t (a)", "idx", "t"},
		"if not exists":    {"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx ON t (a)", "idx", "t"},
		"mixed case":       {"create Unique index Concurrently if not exists Idx_A on T (a)", "idx_a", "T"},
		"quoted":           {`CREATE INDEX CONCURRENTLY "Idx ""A"" ON" ON "My Table" (a)`, `Idx "A" ON`, `"My Table"`},
		"qualified table":  {`CREATE INDEX CONCURRENTLY idx ON ops . "T" (a)`, "idx", `ops."T"`},
		"qualified index":  {"CREATE INDEX CONCURRENTLY ops.idx ON ops.t (a)", "idx", "ops.t"},
		"only":             {"CREATE INDEX CONCURRENTLY idx ON ONLY t (a)", "idx", "t"},
		"comments between": {"-- why\nCREATE /* x */ INDEX CONCURRENTLY -- y\n idx ON t (a)", "idx", "t"},
		"no spaces":        {"CREATE INDEX CONCURRENTLY idx ON t(a)", "idx", "t"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok, err := parseConcurrentIndex(tt.sql)
			if err != nil || !ok {
				t.Fatalf("parseConcurrentIndex() = %v, %v, want an index", ok, err)
			}
			if got.name != tt.name || got.table != tt.table {
				t.Fatalf("parseConcurrentIndex() = %+v, want name %q and table %q", got, tt.name, tt.table)
			}
		})
	}

	for _, sql := range []string{
		"CREATE INDEX idx ON t (a)",
		"CREATE TABLE concurrently (id int)",
		"DROP INDEX CONCURRENTLY idx",
		"REINDEX INDEX CONCURRENTLY idx",
		"SELECT 'CREATE INDEX CONCURRENTLY idx ON t (a)'",
	} {
		if _, ok, err := parseConcurrentIndex(sql); ok || err != nil {
			t.Errorf("parseConcurrentIndex(%q) = %v, %v, want no index", sql, ok, err)
		}
	}
	for _, sql := range []string{"CREATE INDEX CONCURRENTLY ON t (a)", "CREATE INDEX CONCURRENTLY"} {
		if _, _, err := parseConcurrentIndex(sql); err == nil {
			t.Errorf("parseConcurrentIndex(%q) error = nil, want an error", sql)
		}
	}
}
