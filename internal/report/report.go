// Package report renders pglocksim results in text, JSON, SARIF, and Markdown formats.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/glacerous/pglocksim/internal/sim"
	"github.com/glacerous/pglocksim/internal/sqllex"
)

const maxSQLDisplayLen = 140

// Prepare returns a copy of r with optional SQL literal redaction applied.
func Prepare(r sim.Result, redact bool) sim.Result {
	out := r
	out.Statements = make([]sim.StatementTrace, len(r.Statements))
	for i, st := range r.Statements {
		if redact {
			st.SQL = sqllex.RedactLiterals(st.SQL)
		}
		out.Statements[i] = st
	}
	out.Findings = make([]sim.Finding, len(r.Findings))
	for i, f := range r.Findings {
		if redact {
			f.SQL = sqllex.RedactLiterals(f.SQL)
		}
		out.Findings[i] = f
	}
	return out
}

// WriteJSON writes deterministic indented JSON to w.
func WriteJSON(w io.Writer, r sim.Result, redact bool) error {
	p := Prepare(r, redact)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(p)
}

// WriteText writes human-readable output to w. When traceMode is true, each
// executed statement's locks, rewrites, and cascade proofs are printed first.
func WriteText(w io.Writer, r sim.Result, traceMode, redact bool) error {
	p := Prepare(r, redact)
	errs, warns := countSeverities(p.Findings)
	if _, err := fmt.Fprintf(w, "pglocksim pg=%s tx_mode=%s files=%d stmts=%d errors=%d warns=%d suppressed=%d duration=%dms\n",
		p.PGVersion, p.TxMode, len(p.Files), len(p.Statements), errs, warns, p.Suppressed, p.DurationMs); err != nil {
		return err
	}

	if traceMode && len(p.Statements) > 0 {
		if _, err := fmt.Fprintln(w, "\ntrace:"); err != nil {
			return err
		}
		for _, st := range p.Statements {
			txLabel := "autocommit"
			if st.InTx {
				txLabel = "tx"
			}
			if _, err := fmt.Fprintf(w, "  %s:%d [%s] lock_timeout=%s statement_timeout=%s (%dms)\n    sql: %s\n",
				st.File, st.StartLine, txLabel, st.LockTimeout, st.StatementTimeout, st.DurationMs, normalizeSQL(st.SQL)); err != nil {
				return err
			}
			if len(st.Locks) > 0 {
				var parts []string
				for _, l := range st.Locks {
					name := l.QualifiedName()
					if name == "" {
						name = fmt.Sprintf("oid=%d", l.Relation)
					}
					parts = append(parts, fmt.Sprintf("%s(%s)", l.Mode, name))
				}
				if _, err := fmt.Fprintf(w, "    locks: %s\n", strings.Join(parts, ", ")); err != nil {
					return err
				}
			}
			for _, rw := range st.Rewrites {
				if _, err := fmt.Fprintf(w, "    rewrite: %s %s relfilenode %d -> %d\n",
					rw.Kind, rw.Relation, rw.OldRelfilenode, rw.NewRelfilenode); err != nil {
					return err
				}
			}
			for _, c := range st.Cascades {
				status := "not-queued"
				if c.MigrationQueued {
					var blocked []string
					if c.BlockedReads {
						blocked = append(blocked, "SELECT")
					}
					if c.BlockedWrites {
						blocked = append(blocked, "WRITE")
					}
					if c.BlockedRowShare {
						blocked = append(blocked, "FOR UPDATE")
					}
					if len(blocked) > 0 {
						status = fmt.Sprintf("%s -> migration -> [%s]", c.BlockerRole, strings.Join(blocked, ", "))
					} else {
						status = fmt.Sprintf("%s -> migration -> [none]", c.BlockerRole)
					}
				}
				if c.LockTimeoutAborted {
					status += " (aborted 55P03)"
				}
				if _, err := fmt.Fprintf(w, "    cascade[%s]: %s (%dms)\n", c.Target, status, c.WaitMs); err != nil {
					return err
				}
			}
			if st.Error != "" {
				if _, err := fmt.Fprintf(w, "    error: %s\n", st.Error); err != nil {
					return err
				}
			}
		}
	}

	if len(p.Findings) > 0 {
		if _, err := fmt.Fprintln(w, "\nfindings:"); err != nil {
			return err
		}
		for _, f := range p.Findings {
			loc := fmt.Sprintf("%s:%d", f.File, f.Line)
			if f.Relation != "" {
				loc += " " + f.Relation
			}
			if _, err := fmt.Fprintf(w, "  [%s] %s (%s) %s\n    sql: %s\n    fix: %s\n",
				f.Severity, f.RuleID, loc, f.Message, normalizeSQL(f.SQL), f.Fix); err != nil {
				return err
			}
			if f.Evidence != "" {
				if _, err := fmt.Fprintf(w, "    evidence: %s\n", f.Evidence); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func countSeverities(findings []sim.Finding) (errs, warns int) {
	for _, f := range findings {
		if f.Severity == "error" {
			errs++
		} else {
			warns++
		}
	}
	return errs, warns
}

func normalizeSQL(s string) string {
	fields := strings.Fields(s)
	out := strings.Join(fields, " ")
	runes := []rune(out)
	if len(runes) > maxSQLDisplayLen {
		return string(runes[:maxSQLDisplayLen-3]) + "..."
	}
	return out
}
