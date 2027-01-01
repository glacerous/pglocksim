package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glacerous/pglocksim/internal/sim"
)

func TestDispatchUsageAndRulesAndVersion(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := dispatch([]string{"version"}, &out, &errBuf); code != 0 || !strings.HasPrefix(out.String(), "pglocksim ") {
		t.Fatalf("version code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := dispatch([]string{"rules"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "lock-queue-cascade") {
		t.Fatalf("rules code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := dispatch([]string{"unknown"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown cmd code=%d, want 2", code)
	}
}

func TestLoadSQLInputsSorted(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"002_second.sql", "001_first.sql", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := loadSQLInputs([]string{dir})
	if err != nil {
		t.Fatalf("loadSQLInputs: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("got %d files, want 2", len(files))
	}
	if !strings.HasSuffix(files[0].Path, "001_first.sql") || !strings.HasSuffix(files[1].Path, "002_second.sql") {
		t.Fatalf("unexpected sort order: %+v", files)
	}
}

func TestHasFailureThreshold(t *testing.T) {
	warns := []sim.Finding{{RuleID: "missing-statement-timeout", Severity: "warn"}}
	if hasFailure(warns, "error") {
		t.Fatal("warn-only findings must not fail with failOn=error")
	}
	if !hasFailure(warns, "warn") {
		t.Fatal("warn-only findings must fail with failOn=warn")
	}
}
