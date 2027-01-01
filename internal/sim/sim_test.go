package sim

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/glacerous/pglocksim/internal/pgcluster"
)

var testClusterDSN string

func TestMain(m *testing.M) {
	workDir := filepath.Join("..", "..", ".tmp-pgtest")
	cl, err := pgcluster.StartEphemeral(pgcluster.Options{WorkDir: workDir})
	if err != nil {
		fmt.Fprintf(os.Stderr, "start test postgres: %v\n", err)
		os.Exit(1)
	}
	testClusterDSN = cl.AdminDSN
	code := m.Run()
	_ = cl.Close()
	os.Exit(code)
}

const baseSchema = `
CREATE TABLE parents (
	id int PRIMARY KEY,
	label text NOT NULL
);

CREATE TABLE items (
	id int PRIMARY KEY,
	parent_id int NOT NULL,
	name text NOT NULL,
	note varchar(50),
	code int NOT NULL,
	qty int NOT NULL
);
`

const baseSeed = `
INSERT INTO parents (id, label) VALUES (1, 'alpha'), (2, 'beta');
INSERT INTO items (id, parent_id, name, note, code, qty)
SELECT g, 1, 'item-' || g, 'ok', g, g FROM generate_series(1, 50) AS g;
`

func runSim(t *testing.T, migrationSQL, txMode string) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, Options{
		DSN:            testClusterDSN,
		SchemaFiles:    []SQLFile{{Path: "schema.sql", Content: baseSchema}},
		SeedFiles:      []SQLFile{{Path: "seed.sql", Content: baseSeed}},
		MigrationFiles: []SQLFile{{Path: "001_test.sql", Content: migrationSQL}},
		TxMode:         txMode,
		ProbeTimeout:   500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	return res
}

func hasRule(findings []Finding, ruleID string) bool {
	for _, f := range findings {
		if f.RuleID == ruleID {
			return true
		}
	}
	return false
}

func hasRuleOnRelation(findings []Finding, ruleID, rel string) bool {
	for _, f := range findings {
		if f.RuleID == ruleID && f.Relation == rel {
			return true
		}
	}
	return false
}

func TestAddColumnConstantDefaultNoRewrite(t *testing.T) {
	res := runSim(t, "ALTER TABLE items ADD COLUMN flag int NOT NULL DEFAULT 42;", "auto")
	if hasRule(res.Findings, "table-rewrite") {
		t.Fatalf("unexpected table-rewrite for constant default in PG 18: %+v", res.Findings)
	}
	for _, want := range []string{"lock-blocks-reads", "lock-blocks-writes", "lock-queue-cascade", "missing-lock-timeout"} {
		if !hasRule(res.Findings, want) {
			t.Errorf("expected rule %q, got findings: %+v", want, res.Findings)
		}
	}
}

func TestAddColumnVolatileDefaultRewrites(t *testing.T) {
	// now() is STABLE (metadata-only in PG 11+); clock_timestamp() is VOLATILE and rewrites.
	stable := runSim(t, "ALTER TABLE items ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();", "auto")
	if hasRuleOnRelation(stable.Findings, "table-rewrite", "public.items") {
		t.Fatalf("unexpected table-rewrite for STABLE default now() in PG 18: %+v", stable.Findings)
	}

	volatile := runSim(t, "ALTER TABLE items ADD COLUMN created_at timestamptz NOT NULL DEFAULT clock_timestamp();", "auto")
	if !hasRuleOnRelation(volatile.Findings, "table-rewrite", "public.items") {
		t.Fatalf("expected table-rewrite on public.items for VOLATILE default clock_timestamp(), got: %+v", volatile.Findings)
	}
}

func TestAlterColumnTypeRewriteVsBinaryCoercible(t *testing.T) {
	safe := runSim(t, "ALTER TABLE items ALTER COLUMN note TYPE text;", "auto")
	if hasRule(safe.Findings, "table-rewrite") {
		t.Fatalf("unexpected table-rewrite for varchar(50)->text: %+v", safe.Findings)
	}

	unsafe := runSim(t, "ALTER TABLE items ALTER COLUMN code TYPE bigint;", "auto")
	if !hasRuleOnRelation(unsafe.Findings, "table-rewrite", "public.items") {
		t.Fatalf("expected table-rewrite for int->bigint, got: %+v", unsafe.Findings)
	}
}

func TestCreateIndexBlocksWritesOnly(t *testing.T) {
	res := runSim(t, "CREATE INDEX idx_items_name ON items (name);", "auto")
	if !hasRule(res.Findings, "lock-blocks-writes") {
		t.Errorf("expected lock-blocks-writes, got: %+v", res.Findings)
	}
	if !hasRule(res.Findings, "lock-queue-cascade") {
		t.Errorf("expected lock-queue-cascade, got: %+v", res.Findings)
	}
	if hasRule(res.Findings, "lock-blocks-reads") {
		t.Errorf("unexpected lock-blocks-reads for CREATE INDEX (SHARE allows SELECT): %+v", res.Findings)
	}
}

func TestCreateIndexConcurrently(t *testing.T) {
	safe := runSim(t, "CREATE INDEX CONCURRENTLY idx_items_name ON items (name);", "auto")
	for _, bad := range []string{"lock-blocks-reads", "lock-blocks-writes", "lock-queue-cascade", "concurrent-in-tx"} {
		if hasRule(safe.Findings, bad) {
			t.Errorf("unexpected %q for CONCURRENTLY in auto mode: %+v", bad, safe.Findings)
		}
	}

	inTx := runSim(t, "BEGIN;\nCREATE INDEX CONCURRENTLY idx_items_name ON items (name);\nCOMMIT;", "auto")
	if !hasRule(inTx.Findings, "concurrent-in-tx") {
		t.Fatalf("expected concurrent-in-tx inside BEGIN...COMMIT, got: %+v", inTx.Findings)
	}
}

func TestCheckConstraintInlineVsNotValid(t *testing.T) {
	inline := runSim(t, "ALTER TABLE items ADD CONSTRAINT ck_qty CHECK (qty > 0);", "auto")
	if !hasRule(inline.Findings, "full-table-validation-scan") {
		t.Errorf("expected full-table-validation-scan, got: %+v", inline.Findings)
	}
	if !hasRule(inline.Findings, "lock-blocks-reads") {
		t.Errorf("expected lock-blocks-reads, got: %+v", inline.Findings)
	}

	safe := runSim(t, `
ALTER TABLE items ADD CONSTRAINT ck_qty CHECK (qty > 0) NOT VALID;
ALTER TABLE items VALIDATE CONSTRAINT ck_qty;
`, "auto")
	if hasRule(safe.Findings, "full-table-validation-scan") {
		t.Errorf("unexpected full-table-validation-scan for NOT VALID + VALIDATE: %+v", safe.Findings)
	}
	// Line 2 (ADD CONSTRAINT ... NOT VALID) briefly takes ACCESS EXCLUSIVE without scanning;
	// line 3 (VALIDATE CONSTRAINT) uses ShareUpdateExclusiveLock and must not block reads or writes.
	for _, f := range safe.Findings {
		if f.Line == 3 && (f.RuleID == "lock-blocks-reads" || f.RuleID == "lock-blocks-writes") {
			t.Errorf("unexpected blocking finding on VALIDATE CONSTRAINT (line 3): %+v", f)
		}
	}
}

func TestForeignKeyLocksParentTable(t *testing.T) {
	res := runSim(t, "ALTER TABLE items ADD CONSTRAINT fk_items_parent FOREIGN KEY (parent_id) REFERENCES parents(id);", "auto")
	if !hasRuleOnRelation(res.Findings, "fk-target-lock", "public.parents") {
		t.Errorf("expected fk-target-lock on public.parents, got: %+v", res.Findings)
	}
	if !hasRuleOnRelation(res.Findings, "lock-blocks-writes", "public.parents") {
		t.Errorf("expected lock-blocks-writes on public.parents, got: %+v", res.Findings)
	}
}

func TestLockTimeoutAbortsCleanly(t *testing.T) {
	res := runSim(t, `
SET lock_timeout = '150ms';
ALTER TABLE items ADD COLUMN extra text;
`, "auto")
	if hasRule(res.Findings, "missing-lock-timeout") {
		t.Errorf("unexpected missing-lock-timeout when SET lock_timeout='150ms': %+v", res.Findings)
	}
	if len(res.Statements) < 2 || len(res.Statements[1].Cascades) == 0 {
		t.Fatalf("expected cascade proof on ALTER TABLE, got: %+v", res.Statements)
	}
	if !res.Statements[1].Cascades[0].LockTimeoutAborted {
		t.Errorf("expected LockTimeoutAborted=true (55P03), got: %+v", res.Statements[1].Cascades[0])
	}
}

func TestLockHeldAcrossTransaction(t *testing.T) {
	res := runSim(t, `
BEGIN;
ALTER TABLE items ADD COLUMN extra int;
UPDATE items SET extra = 1;
COMMIT;
`, "auto")
	if !hasRuleOnRelation(res.Findings, "lock-held-across-tx", "public.items") {
		t.Fatalf("expected lock-held-across-tx on UPDATE after ALTER TABLE in same tx, got: %+v", res.Findings)
	}
}

func TestBrandNewTableZeroBlockingFindings(t *testing.T) {
	res := runSim(t, `
CREATE TABLE brand_new (id int PRIMARY KEY, body text);
ALTER TABLE brand_new ADD COLUMN extra int;
`, "auto")
	for _, bad := range []string{"lock-blocks-reads", "lock-blocks-writes", "lock-queue-cascade", "table-rewrite"} {
		if hasRule(res.Findings, bad) {
			t.Errorf("unexpected %q on brand-new table: %+v", bad, res.Findings)
		}
	}
}
