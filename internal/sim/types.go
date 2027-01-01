// Package sim runs SQL migrations against a real PostgreSQL instance across
// two passes to measure lock modes, relfilenode rewrites, validation scans, and
// deterministic lock-queue cascades under concurrent queries.
package sim

import "time"

// SQLFile represents one loaded migration, schema, or seed SQL file.
type SQLFile struct {
	Path    string
	Content string
}

// Options configures a pglocksim run.
type Options struct {
	// DSN connects to an existing PostgreSQL server with CREATEDB privilege.
	// If empty, an ephemeral local cluster is started automatically.
	DSN               string
	PGBinDir          string
	WorkDir           string
	SchemaFiles       []SQLFile
	SeedFiles         []SQLFile
	MigrationFiles    []SQLFile
	TxMode            string // "auto" (default) or "single"
	MaxLockTimeout    time.Duration
	VerifyLockTimeout time.Duration
	ProbeTimeout      time.Duration
	SimulateAll       bool
}

// RuleDef describes one built-in pglocksim rule.
type RuleDef struct {
	ID          string `json:"id"`
	Severity    string `json:"severity"`
	Description string `json:"description"`
}

// Built-in rule definitions.
var builtinRules = []RuleDef{
	{ID: "lock-blocks-reads", Severity: "error", Description: "Live SELECT probe queued behind the migration lock (AccessShareLock conflict)"},
	{ID: "lock-blocks-writes", Severity: "error", Description: "Live write or SELECT FOR UPDATE probe queued behind the migration lock"},
	{ID: "lock-queue-cascade", Severity: "error", Description: "Long-running session blocked the migration and concurrent queries piled up behind it"},
	{ID: "table-rewrite", Severity: "error", Description: "Existing table or TOAST relfilenode changed (full table rewrite)"},
	{ID: "index-rewrite", Severity: "warn", Description: "Existing index relfilenode changed"},
	{ID: "full-table-validation-scan", Severity: "warn", Description: "Constraint added/validated or NOT NULL set with a full scan under lock"},
	{ID: "missing-lock-timeout", Severity: "error", Description: "lock_timeout is 0 (disabled) before a DDL statement taking a heavy lock"},
	{ID: "lock-timeout-too-high", Severity: "warn", Description: "lock_timeout exceeds --max-lock-timeout threshold"},
	{ID: "missing-statement-timeout", Severity: "warn", Description: "statement_timeout is 0 (disabled) before a rewrite, validation scan, or DML statement"},
	{ID: "concurrent-in-tx", Severity: "error", Description: "Non-transactional statement (e.g. CONCURRENTLY) executed inside a transaction block"},
	{ID: "lock-held-across-tx", Severity: "warn", Description: "Strong lock acquired by an earlier statement stays held during later statements in the same transaction"},
	{ID: "fk-target-lock", Severity: "warn", Description: "FOREIGN KEY acquired ShareRowExclusiveLock on the referenced parent table"},
}

// ListRules returns a copy of all built-in rule definitions.
func ListRules() []RuleDef {
	out := make([]RuleDef, len(builtinRules))
	copy(out, builtinRules)
	return out
}

// LockRecord captures one observed pg_locks entry.
type LockRecord struct {
	LockType string `json:"lock_type"`
	Relation uint32 `json:"relation,omitempty"`
	Schema   string `json:"schema,omitempty"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Mode     string `json:"mode"`
	Granted  bool   `json:"granted"`
	FastPath bool   `json:"fast_path,omitempty"`
}

// QualifiedName returns schema.name when available.
func (l LockRecord) QualifiedName() string {
	if l.Schema != "" && l.Name != "" {
		return l.Schema + "." + l.Name
	}
	return l.Name
}

// RewriteRecord captures a physical relfilenode change on a pre-existing relation.
type RewriteRecord struct {
	Relation       string `json:"relation"`
	Kind           string `json:"kind"` // "table", "toast", "index"
	OldRelfilenode uint32 `json:"old_relfilenode"`
	NewRelfilenode uint32 `json:"new_relfilenode"`
}

// CascadeProof records the empirical result of Pass 2 contention probing.
type CascadeProof struct {
	Target             string `json:"target"`
	BlockerRole        string `json:"blocker_role"`
	BlockerPID         int32  `json:"blocker_pid"`
	MigrationPID       int32  `json:"migration_pid"`
	MigrationQueued    bool   `json:"migration_queued"`
	BlockedReads       bool   `json:"blocked_reads"`
	BlockedWrites      bool   `json:"blocked_writes"`
	BlockedRowShare    bool   `json:"blocked_row_share"`
	LockTimeoutAborted bool   `json:"lock_timeout_aborted,omitempty"`
	WaitMs             int64  `json:"wait_ms"`
}

// StatementTrace records everything observed for one SQL statement.
type StatementTrace struct {
	File             string          `json:"file"`
	StartLine        int             `json:"start_line"`
	EndLine          int             `json:"end_line"`
	SQL              string          `json:"sql"`
	InTx             bool            `json:"in_tx"`
	LockTimeout      string          `json:"lock_timeout"`
	StatementTimeout string          `json:"statement_timeout"`
	DurationMs       int64           `json:"duration_ms"`
	Locks            []LockRecord    `json:"locks,omitempty"`
	Rewrites         []RewriteRecord `json:"rewrites,omitempty"`
	Cascades         []CascadeProof  `json:"cascades,omitempty"`
	Error            string          `json:"error,omitempty"`
	SQLState         string          `json:"sqlstate,omitempty"`
}

// Finding represents one actionable violation discovered at runtime.
type Finding struct {
	RuleID   string `json:"rule_id"`
	Severity string `json:"severity"` // "error" or "warn"
	File     string `json:"file"`
	Line     int    `json:"line"`
	Relation string `json:"relation,omitempty"`
	LockMode string `json:"lock_mode,omitempty"`
	Message  string `json:"message"`
	Fix      string `json:"fix"`
	SQL      string `json:"sql"`
	Evidence string `json:"evidence,omitempty"`
}

// Result is the top-level output of Run.
type Result struct {
	PGVersion  string           `json:"pg_version"`
	TxMode     string           `json:"tx_mode"`
	Files      []string         `json:"files"`
	Statements []StatementTrace `json:"statements"`
	Findings   []Finding        `json:"findings"`
	Suppressed int              `json:"suppressed,omitempty"`
	DurationMs int64            `json:"duration_ms"`
}

// LockRank returns a relative severity ordering for PostgreSQL relation lock modes.
func LockRank(mode string) int {
	switch mode {
	case "AccessShareLock":
		return 1
	case "RowShareLock":
		return 2
	case "RowExclusiveLock":
		return 3
	case "ShareUpdateExclusiveLock":
		return 4
	case "ShareLock":
		return 5
	case "ShareRowExclusiveLock":
		return 6
	case "ExclusiveLock":
		return 7
	case "AccessExclusiveLock":
		return 8
	default:
		return 0
	}
}
