package sim

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// RelInfo captures catalog identity and physical storage node for a relation.
type RelInfo struct {
	OID              uint32
	Schema           string
	Name             string
	Kind             string // 'r', 'p', 'i', 'v', 'm', 'S', 't'
	Relfilenode      uint32
	ToastOID         uint32
	ToastRelfilenode uint32
}

// QualifiedName returns schema.name.
func (r RelInfo) QualifiedName() string {
	return r.Schema + "." + r.Name
}

// ConstraintInfo captures pg_constraint rows relevant to scan and FK checks.
type ConstraintInfo struct {
	OID       uint32
	RelOID    uint32
	RefRelOID uint32
	Name      string
	Type      string // 'c', 'f', 'p', 'u', 'n', 'x'
	Validated bool
}

// ColumnKey uniquely identifies a column in pg_attribute.
type ColumnKey struct {
	RelOID uint32
	AttNum int16
}

// ColumnInfo captures NOT NULL state for a column.
type ColumnInfo struct {
	Name    string
	NotNull bool
}

// ConstraintSnapshot combines pg_constraint and pg_attribute NOT NULL state.
type ConstraintSnapshot struct {
	Constraints map[uint32]ConstraintInfo
	Columns     map[ColumnKey]ColumnInfo
}

// TableStats captures sequential scan counters from pg_stat_user_tables.
type TableStats struct {
	SeqScan    int64
	SeqTupRead int64
}

// SnapshotCatalog loads user-space relation OIDs and relfilenodes (including TOAST).
func SnapshotCatalog(ctx context.Context, conn *pgx.Conn) (map[uint32]RelInfo, error) {
	rows, err := conn.Query(ctx, `
		SELECT
			c.oid,
			n.nspname,
			c.relname,
			c.relkind::text,
			c.relfilenode,
			c.reltoastrelid,
			COALESCE(t.relfilenode, 0)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_class t ON t.oid = c.reltoastrelid
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		  AND n.nspname NOT LIKE 'pg_temp_%'
		  AND n.nspname NOT LIKE 'pg_toast_temp_%'
	`)
	if err != nil {
		return nil, fmt.Errorf("snapshot catalog: %w", err)
	}
	defer rows.Close()

	out := make(map[uint32]RelInfo)
	for rows.Next() {
		var r RelInfo
		if err := rows.Scan(&r.OID, &r.Schema, &r.Name, &r.Kind, &r.Relfilenode, &r.ToastOID, &r.ToastRelfilenode); err != nil {
			return nil, fmt.Errorf("scan catalog row: %w", err)
		}
		out[r.OID] = r
	}
	return out, rows.Err()
}

// SnapshotConstraints loads constraints and NOT NULL flags for user tables.
func SnapshotConstraints(ctx context.Context, conn *pgx.Conn) (ConstraintSnapshot, error) {
	snap := ConstraintSnapshot{
		Constraints: make(map[uint32]ConstraintInfo),
		Columns:     make(map[ColumnKey]ColumnInfo),
	}

	cRows, err := conn.Query(ctx, `
		SELECT con.oid, con.conrelid, con.confrelid, con.conname, con.contype::text, con.convalidated
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		  AND n.nspname NOT LIKE 'pg_temp_%'
		  AND con.conrelid <> 0
	`)
	if err != nil {
		return snap, fmt.Errorf("snapshot constraints: %w", err)
	}
	defer cRows.Close()
	for cRows.Next() {
		var ci ConstraintInfo
		if err := cRows.Scan(&ci.OID, &ci.RelOID, &ci.RefRelOID, &ci.Name, &ci.Type, &ci.Validated); err != nil {
			return snap, fmt.Errorf("scan constraint row: %w", err)
		}
		snap.Constraints[ci.OID] = ci
	}
	if err := cRows.Err(); err != nil {
		return snap, err
	}

	aRows, err := conn.Query(ctx, `
		SELECT a.attrelid, a.attnum, a.attname, a.attnotnull
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		  AND n.nspname NOT LIKE 'pg_temp_%'
		  AND c.relkind IN ('r', 'p')
		  AND a.attnum > 0
		  AND NOT a.attisdropped
	`)
	if err != nil {
		return snap, fmt.Errorf("snapshot attributes: %w", err)
	}
	defer aRows.Close()
	for aRows.Next() {
		var relOID uint32
		var attNum int16
		var ci ColumnInfo
		if err := aRows.Scan(&relOID, &attNum, &ci.Name, &ci.NotNull); err != nil {
			return snap, fmt.Errorf("scan attribute row: %w", err)
		}
		snap.Columns[ColumnKey{RelOID: relOID, AttNum: attNum}] = ci
	}
	return snap, aRows.Err()
}

// SnapshotStats flushes pending backend statistics (PG 15+) and reads seq_scan counters.
func SnapshotStats(ctx context.Context, conn *pgx.Conn) (map[uint32]TableStats, error) {
	// Best-effort flush; older servers or restricted roles may not expose this.
	_, _ = conn.Exec(ctx, "SELECT pg_stat_force_next_flush()")

	rows, err := conn.Query(ctx, `
		SELECT relid, COALESCE(seq_scan, 0), COALESCE(seq_tup_read, 0)
		FROM pg_stat_user_tables
	`)
	if err != nil {
		return nil, fmt.Errorf("snapshot stats: %w", err)
	}
	defer rows.Close()

	out := make(map[uint32]TableStats)
	for rows.Next() {
		var oid uint32
		var st TableStats
		if err := rows.Scan(&oid, &st.SeqScan, &st.SeqTupRead); err != nil {
			return nil, fmt.Errorf("scan stats row: %w", err)
		}
		out[oid] = st
	}
	return out, rows.Err()
}

// QueryPIDLocks returns all user-relation locks currently held or awaited by pid.
func QueryPIDLocks(ctx context.Context, conn *pgx.Conn, pid int32) ([]LockRecord, error) {
	rows, err := conn.Query(ctx, `
		SELECT
			l.locktype,
			COALESCE(l.relation, 0),
			COALESCE(n.nspname, ''),
			COALESCE(c.relname, ''),
			COALESCE(c.relkind::text, ''),
			l.mode,
			l.granted,
			l.fastpath
		FROM pg_locks l
		LEFT JOIN pg_class c ON c.oid = l.relation
		LEFT JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE l.pid = $1
		  AND l.locktype = 'relation'
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		  AND n.nspname NOT LIKE 'pg_temp_%'
	`, pid)
	if err != nil {
		return nil, fmt.Errorf("query pg_locks: %w", err)
	}
	defer rows.Close()

	var out []LockRecord
	for rows.Next() {
		var rec LockRecord
		if err := rows.Scan(&rec.LockType, &rec.Relation, &rec.Schema, &rec.Name, &rec.Kind, &rec.Mode, &rec.Granted, &rec.FastPath); err != nil {
			return nil, fmt.Errorf("scan lock row: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// QueryBlockingPIDs returns pg_blocking_pids(pid).
func QueryBlockingPIDs(ctx context.Context, conn *pgx.Conn, pid int32) ([]int32, error) {
	var pids []int32
	if err := conn.QueryRow(ctx, "SELECT pg_blocking_pids($1)", pid).Scan(&pids); err != nil {
		return nil, fmt.Errorf("query pg_blocking_pids: %w", err)
	}
	return pids, nil
}

// ReadTimeouts queries current lock_timeout and statement_timeout on conn.
func ReadTimeouts(ctx context.Context, conn *pgx.Conn) (lockRaw string, lockDur time.Duration, stmtRaw string, stmtDur time.Duration, err error) {
	if err = conn.QueryRow(ctx, "SHOW lock_timeout").Scan(&lockRaw); err != nil {
		return "", 0, "", 0, fmt.Errorf("show lock_timeout: %w", err)
	}
	if err = conn.QueryRow(ctx, "SHOW statement_timeout").Scan(&stmtRaw); err != nil {
		return "", 0, "", 0, fmt.Errorf("show statement_timeout: %w", err)
	}
	lockDur, _ = ParsePGDuration(lockRaw)
	stmtDur, _ = ParsePGDuration(stmtRaw)
	return lockRaw, lockDur, stmtRaw, stmtDur, nil
}

// ParsePGDuration parses PostgreSQL GUC durations such as "0", "150ms", "2s", "5min", "1h".
func ParsePGDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "0" {
		return 0, nil
	}
	units := []struct {
		suffix string
		mult   time.Duration
	}{
		{"us", time.Microsecond},
		{"ms", time.Millisecond},
		{"min", time.Minute},
		{"s", time.Second},
		{"h", time.Hour},
		{"d", 24 * time.Hour},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			numStr := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			val, err := strconv.ParseInt(numStr, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse pg duration %q: %w", s, err)
			}
			return time.Duration(val) * u.mult, nil
		}
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse pg duration %q: %w", s, err)
	}
	return time.Duration(val) * time.Millisecond, nil
}
