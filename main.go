package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/glacerous/pglocksim/internal/report"
	"github.com/glacerous/pglocksim/internal/sim"
)

var version = "v0.1.0-dev"

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}

func makeIgnoreSet(rules []string) map[string]struct{} {
	if len(rules) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(rules))
	for _, r := range rules {
		out[r] = struct{}{}
	}
	return out
}

func main() {
	os.Exit(dispatch(os.Args[1:], os.Stdout, os.Stderr))
}

func dispatch(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	switch args[0] {
	case "check":
		return cmdExec("check", args[1:], stdout, stderr)
	case "run":
		return cmdExec("run", args[1:], stdout, stderr)
	case "rules":
		return cmdRules(stdout)
	case "version", "-v", "--version":
		fmt.Fprintln(stdout, "pglocksim "+version)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "pglocksim: unknown command %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `usage:
  pglocksim check [flags] <migration.sql|dir...>   CI gate: verify locks, rewrites, and queue cascades
  pglocksim run   [flags] <migration.sql|dir...>   trace full lock, relfilenode, and cascade output
  pglocksim rules                                  list built-in rules
  pglocksim version                                print version`)
}

func cmdRules(w io.Writer) int {
	fmt.Fprintf(w, "%-28s %-8s %s\n", "RULE", "SEVERITY", "DESCRIPTION")
	for _, r := range sim.ListRules() {
		fmt.Fprintf(w, "%-28s %-8s %s\n", r.ID, r.Severity, r.Description)
	}
	return 0
}

func cmdExec(sub string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(sub, flag.ContinueOnError)
	fs.SetOutput(stderr)

	dsn := fs.String("dsn", "", "PostgreSQL DSN with CREATEDB privilege (defaults to $DATABASE_URL; omitted starts ephemeral PG)")
	pgBin := fs.String("pg-bin", "", "directory containing initdb and pg_ctl for ephemeral PostgreSQL")
	workDir := fs.String("work-dir", "", "parent directory for ephemeral PostgreSQL cluster data")
	var schemaPaths stringListFlag
	fs.Var(&schemaPaths, "schema", "baseline schema SQL file or directory (repeatable or comma-separated)")
	var seedPaths stringListFlag
	fs.Var(&seedPaths, "seed", "optional seed SQL file or directory (repeatable or comma-separated)")
	txMode := fs.String("tx-mode", "auto", "transaction mode: auto (respect BEGIN/COMMIT) or single (wrap each file)")
	maxLockTimeout := fs.Duration("max-lock-timeout", 5*time.Second, "warn when lock_timeout exceeds this duration")
	verifyLockTimeout := fs.Duration("verify-lock-timeout", 2*time.Second, "wait up to this lock_timeout to verify SQLSTATE 55P03 abort")
	probeTimeout := fs.Duration("probe-timeout", 500*time.Millisecond, "max wait per concurrent lock-queue probe")
	simulateAll := fs.Bool("simulate-all", false, "also run cascade probes for ShareUpdateExclusiveLock")
	format := fs.String("format", "text", "report format (text, json, sarif)")
	reportOut := fs.String("report-out", "", "write report to file path (default stdout)")
	baselinePath := fs.String("baseline", "", "suppress findings listed in baseline JSON file")
	writeBaselinePath := fs.String("write-baseline", "", "write deduplicated baseline JSON file from findings")
	var ignoreRules stringListFlag
	fs.Var(&ignoreRules, "ignore-rule", "rule ID to ignore (repeatable or comma-separated)")
	noStepSummary := fs.Bool("no-step-summary", false, "do not append Markdown summary to $GITHUB_STEP_SUMMARY")
	redact := fs.Bool("redact", false, "redact string literals in reported SQL")
	noFail := fs.Bool("no-fail", false, "exit 0 even when violations are found (check)")
	fail := fs.Bool("fail", false, "exit 1 when violations are found (run)")
	failOn := fs.String("fail-on", "error", "minimum severity that causes exit 1 (error, warn)")
	timeout := fs.Duration("timeout", 2*time.Minute, "overall simulation timeout")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	migPaths := fs.Args()
	if len(migPaths) == 0 {
		fmt.Fprintf(stderr, "pglocksim %s: missing migration SQL file or directory\n", sub)
		return 2
	}
	if *txMode != "auto" && *txMode != "single" {
		fmt.Fprintf(stderr, "pglocksim %s: invalid --tx-mode %q (valid: auto, single)\n", sub, *txMode)
		return 2
	}
	if *failOn != "error" && *failOn != "warn" {
		fmt.Fprintf(stderr, "pglocksim %s: invalid --fail-on %q (valid: error, warn)\n", sub, *failOn)
		return 2
	}

	targetDSN := *dsn
	if targetDSN == "" {
		targetDSN = os.Getenv("DATABASE_URL")
	}

	schemaFiles, err := loadSQLInputs(schemaPaths)
	if err != nil {
		fmt.Fprintf(stderr, "pglocksim %s: %v\n", sub, err)
		return 2
	}
	seedFiles, err := loadSQLInputs(seedPaths)
	if err != nil {
		fmt.Fprintf(stderr, "pglocksim %s: %v\n", sub, err)
		return 2
	}
	migFiles, err := loadSQLInputs(migPaths)
	if err != nil {
		fmt.Fprintf(stderr, "pglocksim %s: %v\n", sub, err)
		return 2
	}
	if len(migFiles) == 0 {
		fmt.Fprintf(stderr, "pglocksim %s: no .sql files found in given paths\n", sub)
		return 2
	}

	var baseSet map[string]struct{}
	if *baselinePath != "" {
		baseSet, err = report.LoadBaseline(*baselinePath)
		if err != nil {
			fmt.Fprintf(stderr, "pglocksim %s: %v\n", sub, err)
			return 2
		}
	}
	ignoreSet := makeIgnoreSet(ignoreRules)

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	res, err := sim.Run(ctx, sim.Options{
		DSN:               targetDSN,
		PGBinDir:          *pgBin,
		WorkDir:           *workDir,
		SchemaFiles:       schemaFiles,
		SeedFiles:         seedFiles,
		MigrationFiles:    migFiles,
		TxMode:            *txMode,
		MaxLockTimeout:    *maxLockTimeout,
		VerifyLockTimeout: *verifyLockTimeout,
		ProbeTimeout:      *probeTimeout,
		SimulateAll:       *simulateAll,
	})
	if err != nil {
		fmt.Fprintf(stderr, "pglocksim %s: %v\n", sub, err)
		return 2
	}

	if *writeBaselinePath != "" {
		if err := report.WriteBaseline(*writeBaselinePath, res.Findings); err != nil {
			fmt.Fprintf(stderr, "pglocksim %s: write baseline: %v\n", sub, err)
			return 2
		}
	}

	active, suppressed := report.FilterFindings(res.Findings, ignoreSet, baseSet)
	res.Findings = active
	res.Suppressed = suppressed

	traceMode := sub == "run"
	if err := writeReport(*reportOut, *format, res, traceMode, *redact, stdout); err != nil {
		fmt.Fprintf(stderr, "pglocksim %s: write report: %v\n", sub, err)
		return 2
	}
	if !*noStepSummary {
		appendStepSummary(res, *redact, stderr)
	}

	shouldFail := (sub == "check" && !*noFail) || (sub == "run" && *fail)
	if shouldFail && hasFailure(active, *failOn) {
		return 1
	}
	return 0
}

func hasFailure(findings []sim.Finding, failOn string) bool {
	for _, f := range findings {
		if failOn == "warn" {
			return true
		}
		if f.Severity == "error" {
			return true
		}
	}
	return false
}

func loadSQLInputs(paths []string) ([]sim.SQLFile, error) {
	var out []sim.SQLFile
	for _, raw := range paths {
		info, err := os.Stat(raw)
		if err != nil {
			return nil, fmt.Errorf("stat %q: %w", raw, err)
		}
		if !info.IsDir() {
			data, err := os.ReadFile(raw)
			if err != nil {
				return nil, fmt.Errorf("read %q: %w", raw, err)
			}
			out = append(out, sim.SQLFile{Path: filepath.ToSlash(raw), Content: string(data)})
			continue
		}
		var dirFiles []string
		err = filepath.WalkDir(raw, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if !d.IsDir() && strings.EqualFold(filepath.Ext(path), ".sql") {
				dirFiles = append(dirFiles, path)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %q: %w", raw, err)
		}
		slices.Sort(dirFiles)
		for _, p := range dirFiles {
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, fmt.Errorf("read %q: %w", p, err)
			}
			out = append(out, sim.SQLFile{Path: filepath.ToSlash(p), Content: string(data)})
		}
	}
	return out, nil
}

func writeReport(path, format string, res sim.Result, traceMode, redact bool, fallback io.Writer) error {
	w := fallback
	var f *os.File
	if path != "" && path != "-" {
		var err error
		f, err = os.Create(path)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	switch strings.ToLower(format) {
	case "json":
		return report.WriteJSON(w, res, redact)
	case "sarif":
		return report.WriteSARIF(w, res, redact)
	case "text", "":
		return report.WriteText(w, res, traceMode, redact)
	default:
		return fmt.Errorf("unknown format %q (valid: text, json, sarif)", format)
	}
}

func appendStepSummary(res sim.Result, redact bool, stderr io.Writer) {
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(stderr, "pglocksim: warning: open GITHUB_STEP_SUMMARY: %v\n", err)
		return
	}
	defer f.Close()
	if err := report.WriteStepSummary(f, res, redact); err != nil {
		fmt.Fprintf(stderr, "pglocksim: warning: write GITHUB_STEP_SUMMARY: %v\n", err)
	}
}
