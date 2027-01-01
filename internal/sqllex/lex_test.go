package sqllex

import "testing"

func TestSplitStatementsLinesAndQuotes(t *testing.T) {
	sql := `-- leading comment
/* nested /* block
   comment */ end */
ALTER TABLE items
  ADD COLUMN note text DEFAULT 'a;b';

DO $$
BEGIN
  PERFORM 1;
  RAISE NOTICE 'semi;colon';
END;
$$;

SELECT E'it\'s;fine', $1;
`
	stmts := SplitStatements(sql)
	if len(stmts) != 3 {
		t.Fatalf("got %d statements, want 3: %#v", len(stmts), stmts)
	}
	if stmts[0].StartLine != 4 || stmts[0].EndLine != 5 {
		t.Fatalf("stmt[0] lines = %d..%d, want 4..5", stmts[0].StartLine, stmts[0].EndLine)
	}
	if stmts[1].StartLine != 7 || stmts[1].EndLine != 12 {
		t.Fatalf("stmt[1] lines = %d..%d, want 7..12", stmts[1].StartLine, stmts[1].EndLine)
	}
	if stmts[2].StartLine != 14 || stmts[2].EndLine != 14 {
		t.Fatalf("stmt[2] lines = %d..%d, want 14..14", stmts[2].StartLine, stmts[2].EndLine)
	}
}

func TestTxControl(t *testing.T) {
	cases := []struct {
		sql  string
		want string
	}{
		{"BEGIN;", "begin"},
		{"START TRANSACTION ISOLATION LEVEL READ COMMITTED;", "begin"},
		{"COMMIT;", "commit"},
		{"END;", "commit"},
		{"ROLLBACK;", "rollback"},
		{"ROLLBACK TO SAVEPOINT sp1;", ""},
		{"ALTER TABLE items ADD COLUMN x int;", ""},
	}
	for _, tc := range cases {
		stmts := SplitStatements(tc.sql)
		if len(stmts) != 1 {
			t.Fatalf("%q: got %d stmts", tc.sql, len(stmts))
		}
		if got := TxControl(stmts[0]); got != tc.want {
			t.Errorf("TxControl(%q) = %q, want %q", tc.sql, got, tc.want)
		}
	}
}

func TestMustRunOutsideTx(t *testing.T) {
	cases := []struct {
		sql  string
		want bool
	}{
		{"CREATE INDEX CONCURRENTLY idx ON items (name);", true},
		{"CREATE UNIQUE INDEX CONCURRENTLY idx ON items (name);", true},
		{"DROP INDEX CONCURRENTLY idx;", true},
		{"REINDEX TABLE CONCURRENTLY items;", true},
		{"VACUUM ANALYZE items;", true},
		{"ALTER TYPE status ADD VALUE 'archived';", true},
		{"CREATE INDEX idx ON items (name);", false},
		{"ALTER TABLE items ADD COLUMN x int DEFAULT 1;", false},
		{"ALTER TABLE items ADD COLUMN note text DEFAULT 'concurrently';", false},
	}
	for _, tc := range cases {
		stmts := SplitStatements(tc.sql)
		if got := MustRunOutsideTx(stmts[0]); got != tc.want {
			t.Errorf("MustRunOutsideTx(%q) = %v, want %v", tc.sql, got, tc.want)
		}
	}
}

func TestRedactLiterals(t *testing.T) {
	in := `INSERT INTO t VALUES ('secret', E'es\'c', $$body$$, 42)`
	got := RedactLiterals(in)
	want := `INSERT INTO t VALUES ('?', '?', '?', 42)`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
