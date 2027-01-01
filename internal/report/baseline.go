package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/glacerous/pglocksim/internal/sim"
	"github.com/glacerous/pglocksim/internal/sqllex"
)

// BaselineEntry represents one suppressed finding in a baseline JSON file.
type BaselineEntry struct {
	Fingerprint string `json:"fingerprint"`
	RuleID      string `json:"rule_id"`
	Relation    string `json:"relation,omitempty"`
	SQLSample   string `json:"sql_sample"`
}

// BaselineFile is the deterministic JSON schema for --baseline / --write-baseline.
type BaselineFile struct {
	Version int             `json:"version"`
	Entries []BaselineEntry `json:"entries"`
}

// Fingerprint computes a stable SHA-256 fingerprint independent of line numbers,
// whitespace, and string literal values.
func Fingerprint(f sim.Finding) string {
	norm := strings.Join(strings.Fields(sqllex.RedactLiterals(f.SQL)), " ")
	sum := sha256.Sum256([]byte(f.RuleID + "\n" + f.Relation + "\n" + norm))
	return hex.EncodeToString(sum[:])
}

// LoadBaseline reads a baseline JSON file and returns its fingerprint set.
func LoadBaseline(path string) (map[string]struct{}, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read baseline %q: %w", path, err)
	}
	var bf BaselineFile
	if err := json.Unmarshal(b, &bf); err != nil {
		return nil, fmt.Errorf("parse baseline %q: %w", path, err)
	}
	set := make(map[string]struct{}, len(bf.Entries))
	for _, e := range bf.Entries {
		if e.Fingerprint != "" {
			set[e.Fingerprint] = struct{}{}
		}
	}
	return set, nil
}

// WriteBaseline writes a sorted, deduplicated baseline JSON file from findings.
func WriteBaseline(path string, findings []sim.Finding) error {
	seen := make(map[string]BaselineEntry, len(findings))
	for _, f := range findings {
		fp := Fingerprint(f)
		if _, ok := seen[fp]; ok {
			continue
		}
		seen[fp] = BaselineEntry{
			Fingerprint: fp,
			RuleID:      f.RuleID,
			Relation:    f.Relation,
			SQLSample:   normalizeSQL(sqllex.RedactLiterals(f.SQL)),
		}
	}
	entries := make([]BaselineEntry, 0, len(seen))
	for _, e := range seen {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b BaselineEntry) int {
		if c := strings.Compare(a.RuleID, b.RuleID); c != 0 {
			return c
		}
		return strings.Compare(a.Fingerprint, b.Fingerprint)
	})
	bf := BaselineFile{Version: 1, Entries: entries}
	data, err := json.MarshalIndent(bf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o644)
}

// FilterFindings removes findings matching ignoreRules or baseline fingerprints.
func FilterFindings(findings []sim.Finding, ignoreRules, baseline map[string]struct{}) (active []sim.Finding, suppressed int) {
	if len(ignoreRules) == 0 && len(baseline) == 0 {
		return findings, 0
	}
	active = make([]sim.Finding, 0, len(findings))
	for _, f := range findings {
		if _, skip := ignoreRules[f.RuleID]; skip {
			suppressed++
			continue
		}
		if len(baseline) > 0 {
			if _, skip := baseline[Fingerprint(f)]; skip {
				suppressed++
				continue
			}
		}
		active = append(active, f)
	}
	return active, suppressed
}
