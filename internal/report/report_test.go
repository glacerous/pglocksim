package report

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glacerous/pglocksim/internal/sim"
)

func sampleResult() sim.Result {
	return sim.Result{
		PGVersion:  "18.4",
		TxMode:     "auto",
		Files:      []string{"migrations/001.sql"},
		DurationMs: 42,
		Statements: []sim.StatementTrace{
			{
				File:             "migrations/001.sql",
				StartLine:        3,
				EndLine:          4,
				SQL:              "ALTER TABLE items ADD COLUMN secret text DEFAULT 'abc';",
				LockTimeout:      "0",
				StatementTimeout: "0",
				DurationMs:       12,
				Locks:            []sim.LockRecord{{Schema: "public", Name: "items", Mode: "AccessExclusiveLock", Granted: true}},
				Cascades: []sim.CascadeProof{
					{Target: "public.items", BlockerRole: "long_reader", MigrationQueued: true, BlockedReads: true, BlockedWrites: true},
				},
			},
		},
		Findings: []sim.Finding{
			{
				RuleID:   "lock-blocks-reads",
				Severity: "error",
				File:     "migrations/001.sql",
				Line:     3,
				Relation: "public.items",
				LockMode: "AccessExclusiveLock",
				Message:  "AccessExclusiveLock blocked live SELECT on public.items",
				Fix:      "set a short lock_timeout",
				SQL:      "ALTER TABLE items ADD COLUMN secret text DEFAULT 'abc';",
				Evidence: "long_reader -> migration -> SELECT",
			},
		},
	}
}

func TestWriteJSONAndSARIFAndStepSummary(t *testing.T) {
	res := sampleResult()

	var jb bytes.Buffer
	if err := WriteJSON(&jb, res, true); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if strings.Contains(jb.String(), "'abc'") {
		t.Fatalf("expected literal redaction in JSON: %s", jb.String())
	}

	var sb bytes.Buffer
	if err := WriteSARIF(&sb, res, false); err != nil {
		t.Fatalf("WriteSARIF: %v", err)
	}
	var doc sarifLog
	if err := json.Unmarshal(sb.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal SARIF: %v", err)
	}
	if doc.Version != "2.1.0" || len(doc.Runs) != 1 || len(doc.Runs[0].Results) != 1 {
		t.Fatalf("unexpected SARIF structure: %+v", doc)
	}
	loc := doc.Runs[0].Results[0].Locations[0].PhysicalLocation
	if loc.ArtifactLocation.URI != "migrations/001.sql" || loc.Region.StartLine != 3 {
		t.Fatalf("unexpected SARIF location: %+v", loc)
	}

	var mb bytes.Buffer
	if err := WriteStepSummary(&mb, res, false); err != nil {
		t.Fatalf("WriteStepSummary: %v", err)
	}
	if !strings.Contains(mb.String(), "migrations/001.sql:3") {
		t.Fatalf("expected file:line in step summary: %s", mb.String())
	}

	var tb bytes.Buffer
	if err := WriteText(&tb, res, true, false); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if !strings.Contains(tb.String(), "long_reader -> migration -> [SELECT, WRITE]") {
		t.Fatalf("expected cascade trace line: %s", tb.String())
	}
}

func TestBaselineRoundTripAndFilter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	findings := sampleResult().Findings
	if err := WriteBaseline(path, findings); err != nil {
		t.Fatalf("WriteBaseline: %v", err)
	}
	base, err := LoadBaseline(path)
	if err != nil {
		t.Fatalf("LoadBaseline: %v", err)
	}
	// Same rule/relation/SQL with different literal and line number should still match.
	variant := findings[0]
	variant.Line = 99
	variant.SQL = "ALTER TABLE items   ADD COLUMN secret text DEFAULT 'xyz';"
	active, suppressed := FilterFindings([]sim.Finding{variant}, nil, base)
	if len(active) != 0 || suppressed != 1 {
		t.Fatalf("expected 0 active / 1 suppressed, got %d / %d", len(active), suppressed)
	}

	active, suppressed = FilterFindings(findings, map[string]struct{}{"lock-blocks-reads": {}}, nil)
	if len(active) != 0 || suppressed != 1 {
		t.Fatalf("expected ignore-rule suppression, got %d / %d", len(active), suppressed)
	}
}
