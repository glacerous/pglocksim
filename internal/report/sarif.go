package report

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/glacerous/pglocksim/internal/sim"
)

type sarifLog struct {
	Version string     `json:"version"`
	Schema  string     `json:"$schema"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name  string      `json:"name"`
	Rules []sarifRule `json:"rules,omitempty"`
}

type sarifRule struct {
	ID               string       `json:"id"`
	ShortDescription sarifMessage `json:"shortDescription"`
	Help             sarifMessage `json:"help"`
}

type sarifResult struct {
	RuleID    string          `json:"ruleId"`
	Level     string          `json:"level"`
	Message   sarifMessage    `json:"message"`
	Locations []sarifLocation `json:"locations"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifLocation struct {
	PhysicalLocation sarifPhysicalLocation  `json:"physicalLocation"`
	LogicalLocations []sarifLogicalLocation `json:"logicalLocations,omitempty"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           sarifRegion           `json:"region"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine int `json:"startLine"`
}

type sarifLogicalLocation struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// WriteSARIF writes a minimal OASIS SARIF 2.1.0 report with real SQL file paths
// and 1-based line numbers for inline PR annotations.
func WriteSARIF(w io.Writer, r sim.Result, redact bool) error {
	p := Prepare(r, redact)
	seenRules := make(map[string]sarifRule)
	ruleOrder := make([]string, 0)
	results := make([]sarifResult, 0, len(p.Findings))

	for _, f := range p.Findings {
		if _, ok := seenRules[f.RuleID]; !ok {
			seenRules[f.RuleID] = sarifRule{
				ID:               f.RuleID,
				ShortDescription: sarifMessage{Text: f.Message},
				Help:             sarifMessage{Text: f.Fix},
			}
			ruleOrder = append(ruleOrder, f.RuleID)
		}
		level := "error"
		if f.Severity == "warn" {
			level = "warning"
		}
		line := f.Line
		if line < 1 {
			line = 1
		}
		uri := filepath.ToSlash(f.File)
		if uri == "" {
			uri = "migration.sql"
		}
		var logical []sarifLogicalLocation
		if f.Relation != "" {
			logical = []sarifLogicalLocation{{Name: "relation=" + f.Relation, Kind: "module"}}
		}
		msg := fmt.Sprintf("%s | sql: %s | fix: %s", f.Message, normalizeSQL(f.SQL), f.Fix)
		if f.Evidence != "" {
			msg += " | evidence: " + f.Evidence
		}
		results = append(results, sarifResult{
			RuleID:  f.RuleID,
			Level:   level,
			Message: sarifMessage{Text: msg},
			Locations: []sarifLocation{
				{
					PhysicalLocation: sarifPhysicalLocation{
						ArtifactLocation: sarifArtifactLocation{URI: uri},
						Region:           sarifRegion{StartLine: line},
					},
					LogicalLocations: logical,
				},
			},
		})
	}

	rulesList := make([]sarifRule, 0, len(ruleOrder))
	for _, id := range ruleOrder {
		rulesList = append(rulesList, seenRules[id])
	}
	doc := sarifLog{
		Version: "2.1.0",
		Schema:  "https://json.schemastore.org/sarif-2.1.0.json",
		Runs: []sarifRun{
			{
				Tool:    sarifTool{Driver: sarifDriver{Name: "pglocksim", Rules: rulesList}},
				Results: results,
			},
		},
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(doc)
}

// WriteStepSummary writes a compact Markdown table suitable for GITHUB_STEP_SUMMARY.
func WriteStepSummary(w io.Writer, r sim.Result, redact bool) error {
	p := Prepare(r, redact)
	errs, warns := countSeverities(p.Findings)
	var b strings.Builder
	fmt.Fprintf(&b, "### pglocksim (`pg %s`, `tx_mode=%s`)\n\n", p.PGVersion, p.TxMode)
	fmt.Fprintf(&b, "Files: **%d** | Statements: **%d** | Errors: **%d** | Warnings: **%d**",
		len(p.Files), len(p.Statements), errs, warns)
	if p.Suppressed > 0 {
		fmt.Fprintf(&b, " | Suppressed: **%d**", p.Suppressed)
	}
	b.WriteString("\n\n")
	if len(p.Findings) == 0 {
		b.WriteString("No lock-queue or rewrite violations found.\n")
	} else {
		b.WriteString("| Severity | Rule | Location | Relation | Lock | Message |\n")
		b.WriteString("| :--- | :--- | :--- | :--- | :--- | :--- |\n")
		for _, f := range p.Findings {
			loc := fmt.Sprintf("%s:%d", filepath.ToSlash(f.File), f.Line)
			rel := strings.ReplaceAll(f.Relation, "|", `\|`)
			lock := strings.ReplaceAll(f.LockMode, "|", `\|`)
			msg := strings.ReplaceAll(f.Message, "|", `\|`)
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | `%s` | %s |\n",
				f.Severity, f.RuleID, loc, rel, lock, msg)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
