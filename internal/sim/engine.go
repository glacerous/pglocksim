package sim

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/glacerous/pglocksim/internal/pgcluster"
	"github.com/glacerous/pglocksim/internal/sqllex"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type parsedStmt struct {
	file string
	stmt sqllex.Statement
}

type lockKey struct {
	rel  uint32
	mode string
}

type heldTableLock struct {
	rel          RelInfo
	maxMode      string
	acquiredLine int
	acquiredFile string
}

// Run executes the two-pass lock and rewrite simulation against PostgreSQL.
func Run(ctx context.Context, opts Options) (Result, error) {
	started := time.Now()
	opts = applyDefaults(opts)

	var cl *pgcluster.Cluster
	adminDSN := opts.DSN
	if adminDSN == "" {
		var err error
		cl, err = pgcluster.StartEphemeral(pgcluster.Options{
			PGBinDir: opts.PGBinDir,
			WorkDir:  opts.WorkDir,
		})
		if err != nil {
			return Result{}, err
		}
		defer cl.Close()
		adminDSN = cl.AdminDSN
	}

	pgVersion, err := queryPGVersion(ctx, adminDSN)
	if err != nil {
		return Result{}, err
	}

	runID := randomHex(4)
	tplDB := "pglocksim_tpl_" + runID
	p1DB := "pglocksim_p1_" + runID
	p2DB := "pglocksim_p2_" + runID

	tplDSN, err := pgcluster.CreateDB(ctx, adminDSN, tplDB)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = pgcluster.DropDB(cleanCtx, adminDSN, tplDB)
	}()

	if err := applySQLFiles(ctx, tplDSN, opts.SchemaFiles); err != nil {
		return Result{}, fmt.Errorf("apply schema: %w", err)
	}
	if err := applySQLFiles(ctx, tplDSN, opts.SeedFiles); err != nil {
		return Result{}, fmt.Errorf("apply seed: %w", err)
	}

	stmts := parseMigrations(opts.MigrationFiles)
	fileNames := make([]string, len(opts.MigrationFiles))
	for i, f := range opts.MigrationFiles {
		fileNames[i] = f.Path
	}

	// Pass 1: discover locks, rewrites, validation scans, timeouts, and implicit targets.
	p1DSN, err := pgcluster.CloneDB(ctx, adminDSN, tplDB, p1DB)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = pgcluster.DropDB(cleanCtx, adminDSN, p1DB)
	}()

	traces, findings, preExistingOIDs, err := runPass1(ctx, p1DSN, stmts, opts)
	if err != nil {
		return Result{}, fmt.Errorf("pass 1: %w", err)
	}

	// Pass 2: deterministic lock-queue cascade probing under real concurrent sessions.
	p2DSN, err := pgcluster.CloneDB(ctx, adminDSN, tplDB, p2DB)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = pgcluster.DropDB(cleanCtx, adminDSN, p2DB)
	}()

	p2Findings, err := runPass2(ctx, p2DSN, stmts, traces, preExistingOIDs, opts)
	if err != nil {
		return Result{}, fmt.Errorf("pass 2: %w", err)
	}
	findings = append(findings, p2Findings...)

	return Result{
		PGVersion:  pgVersion,
		TxMode:     opts.TxMode,
		Files:      fileNames,
		Statements: traces,
		Findings:   findings,
		DurationMs: time.Since(started).Milliseconds(),
	}, nil
}

func applyDefaults(opts Options) Options {
	if opts.TxMode == "" {
		opts.TxMode = "auto"
	}
	if opts.MaxLockTimeout <= 0 {
		opts.MaxLockTimeout = 5 * time.Second
	}
	if opts.VerifyLockTimeout <= 0 {
		opts.VerifyLockTimeout = 2 * time.Second
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = 500 * time.Millisecond
	}
	return opts
}

func connectSimple(ctx context.Context, dsn string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	return pgx.ConnectConfig(ctx, cfg)
}

func queryPGVersion(ctx context.Context, dsn string) (string, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "", fmt.Errorf("connect postgres: %w", err)
	}
	defer conn.Close(ctx)
	var ver string
	if err := conn.QueryRow(ctx, "SHOW server_version").Scan(&ver); err != nil {
		return "", fmt.Errorf("show server_version: %w", err)
	}
	return ver, nil
}

func applySQLFiles(ctx context.Context, dsn string, files []SQLFile) error {
	if len(files) == 0 {
		return nil
	}
	conn, err := connectSimple(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	for _, f := range files {
		if strings.TrimSpace(f.Content) == "" {
			continue
		}
		if _, err := conn.Exec(ctx, f.Content); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	return nil
}

func parseMigrations(files []SQLFile) []parsedStmt {
	var out []parsedStmt
	for _, f := range files {
		for _, s := range sqllex.SplitStatements(f.Content) {
			out = append(out, parsedStmt{file: f.Path, stmt: s})
		}
	}
	return out
}

func runPass1(ctx context.Context, dsn string, stmts []parsedStmt, opts Options) ([]StatementTrace, []Finding, map[uint32]RelInfo, error) {
	conn, err := connectSimple(ctx, dsn)
	if err != nil {
		return nil, nil, nil, err
	}
	defer conn.Close(ctx)

	obsConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, nil, nil, err
	}
	defer obsConn.Close(ctx)

	preCat, err := SnapshotCatalog(ctx, conn)
	if err != nil {
		return nil, nil, nil, err
	}

	preExisting := make(map[uint32]RelInfo, len(preCat))
	for oid, r := range preCat {
		preExisting[oid] = r
	}

	traces := make([]StatementTrace, 0, len(stmts))
	var findings []Finding

	inUserTx := false
	prevHeldLocks := make(map[lockKey]struct{})

	// Single-tx mode wraps each file implicitly unless the file manages transactions itself.
	if opts.TxMode == "single" && len(stmts) > 0 {
		if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
			return nil, nil, nil, fmt.Errorf("begin single tx: %w", err)
		}
		inUserTx = true
	}

	var curFile string
	for _, ps := range stmts {
		if opts.TxMode == "single" && curFile != "" && curFile != ps.file {
			_, _ = conn.Exec(ctx, "COMMIT")
			clear(prevHeldLocks)
			if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
				return nil, nil, nil, fmt.Errorf("begin next file tx: %w", err)
			}
			inUserTx = true
		}
		curFile = ps.file

		stmtStart := time.Now()
		lockRaw, lockDur, stmtRaw, stmtDur, err := ReadTimeouts(ctx, conn)
		if err != nil {
			return nil, nil, nil, err
		}

		tr := StatementTrace{
			File:             ps.file,
			StartLine:        ps.stmt.StartLine,
			EndLine:          ps.stmt.EndLine,
			SQL:              ps.stmt.SQL,
			InTx:             inUserTx,
			LockTimeout:      lockRaw,
			StatementTimeout: stmtRaw,
		}

		txCtl := sqllex.TxControl(ps.stmt)
		if txCtl != "" {
			if _, execErr := conn.Exec(ctx, ps.stmt.SQL); execErr != nil {
				tr.Error = execErr.Error()
				tr.SQLState = pgSQLState(execErr)
			}
			switch txCtl {
			case "begin":
				inUserTx = true
			case "commit", "rollback":
				inUserTx = false
				clear(prevHeldLocks)
			}
			tr.DurationMs = time.Since(stmtStart).Milliseconds()
			traces = append(traces, tr)
			continue
		}

		if sqllex.IsNoopControl(ps.stmt) {
			if _, execErr := conn.Exec(ctx, ps.stmt.SQL); execErr != nil {
				tr.Error = execErr.Error()
				tr.SQLState = pgSQLState(execErr)
			}
			tr.DurationMs = time.Since(stmtStart).Milliseconds()
			traces = append(traces, tr)
			continue
		}

		beforeCat, err := SnapshotCatalog(ctx, obsConn)
		if err != nil {
			return nil, nil, nil, err
		}
		beforeCons, err := SnapshotConstraints(ctx, obsConn)
		if err != nil {
			return nil, nil, nil, err
		}
		beforeStats, err := SnapshotStats(ctx, obsConn)
		if err != nil {
			return nil, nil, nil, err
		}

		var observed []LockRecord
		var execErr error
		pid := conn.PgConn().PID()

		switch {
		case inUserTx:
			_, spErr := conn.Exec(ctx, "SAVEPOINT pglocksim_p1_sp")
			if spErr != nil {
				execErr = spErr
				break
			}
			_, execErr = conn.Exec(ctx, ps.stmt.SQL)
			if execErr != nil {
				_, _ = conn.Exec(ctx, "ROLLBACK TO SAVEPOINT pglocksim_p1_sp")
				_, _ = conn.Exec(ctx, "RELEASE SAVEPOINT pglocksim_p1_sp")
				if pgSQLState(execErr) == "25001" && sqllex.MustRunOutsideTx(ps.stmt) {
					findings = append(findings, Finding{
						RuleID:   "concurrent-in-tx",
						Severity: "error",
						File:     ps.file,
						Line:     ps.stmt.StartLine,
						Message:  "cannot run inside a transaction block (SQLSTATE 25001)",
						Fix:      "move this statement out of BEGIN...COMMIT (or run with --tx-mode=auto)",
						SQL:      ps.stmt.SQL,
						Evidence: execErr.Error(),
					})
				}
			} else {
				_, _ = conn.Exec(ctx, "RELEASE SAVEPOINT pglocksim_p1_sp")
				locks, lErr := QueryPIDLocks(ctx, conn, int32(pid))
				if lErr == nil {
					for _, l := range locks {
						k := lockKey{rel: l.Relation, mode: l.Mode}
						if _, seen := prevHeldLocks[k]; !seen {
							observed = append(observed, l)
							prevHeldLocks[k] = struct{}{}
						}
					}
				}
			}

		case sqllex.MustRunOutsideTx(ps.stmt):
			stopObs, waitObs := startLockObserver(ctx, obsConn, int32(pid), 2*time.Millisecond)
			_, execErr = conn.Exec(ctx, ps.stmt.SQL)
			observed = stopObs()
			waitObs()

		default:
			if _, bErr := conn.Exec(ctx, "BEGIN"); bErr != nil {
				execErr = bErr
				break
			}
			_, execErr = conn.Exec(ctx, ps.stmt.SQL)
			if execErr == nil {
				locks, lErr := QueryPIDLocks(ctx, conn, int32(pid))
				if lErr == nil {
					observed = locks
				}
				_, execErr = conn.Exec(ctx, "COMMIT")
			} else {
				_, _ = conn.Exec(ctx, "ROLLBACK")
			}
		}

		if execErr != nil {
			tr.Error = execErr.Error()
			tr.SQLState = pgSQLState(execErr)
		}
		tr.Locks = dedupeLocks(observed)

		afterCat, err := SnapshotCatalog(ctx, obsConn)
		if err != nil {
			return nil, nil, nil, err
		}
		afterCons, err := SnapshotConstraints(ctx, obsConn)
		if err != nil {
			return nil, nil, nil, err
		}
		afterStats, err := SnapshotStats(ctx, obsConn)
		if err != nil {
			return nil, nil, nil, err
		}

		tr.Rewrites = detectRewrites(beforeCat, afterCat, preExisting)
		tr.DurationMs = time.Since(stmtStart).Milliseconds()

		// Emit table-rewrite / index-rewrite findings.
		hasRewrite := false
		for _, rw := range tr.Rewrites {
			if rw.Kind == "table" || rw.Kind == "toast" {
				hasRewrite = true
				findings = append(findings, Finding{
					RuleID:   "table-rewrite",
					Severity: "error",
					File:     ps.file,
					Line:     ps.stmt.StartLine,
					Relation: rw.Relation,
					Message:  fmt.Sprintf("%s relfilenode changed (%d -> %d); PostgreSQL rewrote the entire relation", rw.Kind, rw.OldRelfilenode, rw.NewRelfilenode),
					Fix:      "use expand/contract (add nullable column, backfill in batches, swap) to avoid full table rewrite",
					SQL:      ps.stmt.SQL,
					Evidence: fmt.Sprintf("relfilenode %d -> %d", rw.OldRelfilenode, rw.NewRelfilenode),
				})
			} else {
				findings = append(findings, Finding{
					RuleID:   "index-rewrite",
					Severity: "warn",
					File:     ps.file,
					Line:     ps.stmt.StartLine,
					Relation: rw.Relation,
					Message:  fmt.Sprintf("index relfilenode changed (%d -> %d)", rw.OldRelfilenode, rw.NewRelfilenode),
					Fix:      "use REINDEX CONCURRENTLY or create a new index CONCURRENTLY and swap",
					SQL:      ps.stmt.SQL,
					Evidence: fmt.Sprintf("relfilenode %d -> %d", rw.OldRelfilenode, rw.NewRelfilenode),
				})
			}
		}

		// Detect full-table validation scans and FK parent locks on pre-existing tables.
		hasScan, scanFindings, fkFindings := detectConstraintsAndFKs(ps, beforeCons, afterCons, beforeStats, afterStats, preExisting, tr.Locks)
		findings = append(findings, scanFindings...)
		findings = append(findings, fkFindings...)

		// Check lock_timeout / statement_timeout on statements touching pre-existing relations.
		maxPreRank, maxPreMode, maxPreRel := maxPreExistingLock(tr.Locks, preExisting)
		if maxPreRank >= LockRank("ShareUpdateExclusiveLock") {
			if lockDur == 0 {
				sev := "warn"
				if maxPreRank >= LockRank("ShareLock") || hasRewrite || hasScan {
					sev = "error"
				}
				findings = append(findings, Finding{
					RuleID:   "missing-lock-timeout",
					Severity: sev,
					File:     ps.file,
					Line:     ps.stmt.StartLine,
					Relation: maxPreRel,
					LockMode: maxPreMode,
					Message:  fmt.Sprintf("lock_timeout is 0 before statement taking %s", maxPreMode),
					Fix:      "set a bounded lock_timeout (for example SET lock_timeout = '2s') and retry safely",
					SQL:      ps.stmt.SQL,
					Evidence: "SHOW lock_timeout = " + lockRaw,
				})
			} else if lockDur > opts.MaxLockTimeout {
				findings = append(findings, Finding{
					RuleID:   "lock-timeout-too-high",
					Severity: "warn",
					File:     ps.file,
					Line:     ps.stmt.StartLine,
					Relation: maxPreRel,
					LockMode: maxPreMode,
					Message:  fmt.Sprintf("lock_timeout %s exceeds max %s", lockRaw, opts.MaxLockTimeout),
					Fix:      fmt.Sprintf("lower lock_timeout to <= %s to avoid stalling production queues", opts.MaxLockTimeout),
					SQL:      ps.stmt.SQL,
					Evidence: "SHOW lock_timeout = " + lockRaw,
				})
			}
		}

		isDML := isDMLStatement(ps.stmt)
		if (hasRewrite || hasScan || isDML) && stmtDur == 0 {
			if isDML && maxPreRank == 0 {
				// Skip DML targeting only brand-new tables unless rewriting/scanning.
			} else {
				findings = append(findings, Finding{
					RuleID:   "missing-statement-timeout",
					Severity: "warn",
					File:     ps.file,
					Line:     ps.stmt.StartLine,
					Relation: maxPreRel,
					LockMode: maxPreMode,
					Message:  "statement_timeout is 0 before rewrite, validation scan, or DML statement",
					Fix:      "set a bounded statement_timeout (for example SET statement_timeout = '30s')",
					SQL:      ps.stmt.SQL,
					Evidence: "SHOW statement_timeout = " + stmtRaw,
				})
			}
		}

		traces = append(traces, tr)
	}

	if inUserTx && opts.TxMode == "single" {
		_, _ = conn.Exec(ctx, "COMMIT")
	}

	return traces, findings, preExisting, nil
}

func runPass2(ctx context.Context, dsn string, stmts []parsedStmt, traces []StatementTrace, preExisting map[uint32]RelInfo, opts Options) ([]Finding, error) {
	mConn, err := connectSimple(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer mConn.Close(ctx)

	obsConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer obsConn.Close(ctx)

	var findings []Finding
	inUserTx := false
	heldLocks := make(map[uint32]heldTableLock)

	if opts.TxMode == "single" && len(stmts) > 0 {
		if _, err := mConn.Exec(ctx, "BEGIN"); err != nil {
			return nil, fmt.Errorf("pass2 begin single tx: %w", err)
		}
		inUserTx = true
	}

	var curFile string
	minSimRank := LockRank("ShareLock")
	if opts.SimulateAll {
		minSimRank = LockRank("ShareUpdateExclusiveLock")
	}

	for i, ps := range stmts {
		if opts.TxMode == "single" && curFile != "" && curFile != ps.file {
			_, _ = mConn.Exec(ctx, "COMMIT")
			clear(heldLocks)
			if _, err := mConn.Exec(ctx, "BEGIN"); err != nil {
				return nil, fmt.Errorf("pass2 begin next file tx: %w", err)
			}
			inUserTx = true
		}
		curFile = ps.file

		txCtl := sqllex.TxControl(ps.stmt)
		if txCtl != "" {
			_, _ = mConn.Exec(ctx, ps.stmt.SQL)
			switch txCtl {
			case "begin":
				inUserTx = true
			case "commit", "rollback":
				inUserTx = false
				clear(heldLocks)
			}
			continue
		}
		if sqllex.IsNoopControl(ps.stmt) {
			_, _ = mConn.Exec(ctx, ps.stmt.SQL)
			continue
		}

		// Skip statements that failed with 25001 in Pass 1 so Pass 2 stays aligned.
		if traces[i].SQLState == "25001" {
			continue
		}

		// Determine pre-existing heap/partitioned targets needing cascade simulation.
		targets := selectCascadeTargets(traces[i].Locks, preExisting, minSimRank)

		// Scenario B: check whether strong locks from earlier statements in this tx
		// still block concurrent probes during this statement.
		if inUserTx && len(heldLocks) > 0 {
			for oid, hl := range heldLocks {
				if traces[i].StartLine == hl.acquiredLine && traces[i].File == hl.acquiredFile {
					continue
				}
				if LockRank(hl.maxMode) < LockRank("ShareLock") {
					continue
				}
				readBlk, writeBlk, _ := probeAgainstPID(ctx, dsn, obsConn, int32(mConn.PgConn().PID()), hl.rel, minDur(opts.ProbeTimeout, 150*time.Millisecond))
				if readBlk || writeBlk {
					blocked := formatBlockedOps(readBlk, writeBlk, false)
					findings = append(findings, Finding{
						RuleID:   "lock-held-across-tx",
						Severity: "warn",
						File:     ps.file,
						Line:     ps.stmt.StartLine,
						Relation: hl.rel.QualifiedName(),
						LockMode: hl.maxMode,
						Message:  fmt.Sprintf("%s acquired on line %d stays held during this statement and blocks %s", hl.maxMode, hl.acquiredLine, blocked),
						Fix:      "commit the DDL transaction before running follow-up DML/backfills or split into separate migrations",
						SQL:      ps.stmt.SQL,
						Evidence: fmt.Sprintf("held since line %d on oid=%d", hl.acquiredLine, oid),
					})
				}
			}
		}

		if len(targets) == 0 || sqllex.MustRunOutsideTx(ps.stmt) {
			// Execute directly so subsequent statements see updated schema.
			_, _ = mConn.Exec(ctx, ps.stmt.SQL)
			recordHeldLocks(heldLocks, traces[i].Locks, preExisting, inUserTx, ps.file, ps.stmt.StartLine)
			continue
		}

		// Scenario A: deterministic lock-queue cascade against each target table.
		lockRaw, lockDur, _, _, _ := ReadTimeouts(ctx, mConn)
		stmtExecuted := false

		for ti, tgt := range targets {
			isFinalTarget := ti == len(targets)-1
			// When probing multiple targets for one statement (e.g. FK child + parent),
			// roll back non-final attempts so the next probe doesn't fail with "already exists".
			rollbackAfter := !isFinalTarget
			startedTempTx := false
			if rollbackAfter && !inUserTx {
				if _, err := mConn.Exec(ctx, "BEGIN"); err == nil {
					startedTempTx = true
				}
			}
			proof, fnd := runCascadeProbe(ctx, dsn, mConn, obsConn, ps, tgt.rel, tgt.mode, inUserTx || startedTempTx, lockDur, rollbackAfter, opts)
			if startedTempTx {
				_, _ = mConn.Exec(ctx, "ROLLBACK")
			}
			traces[i].Cascades = append(traces[i].Cascades, proof)
			findings = append(findings, fnd...)

			if isFinalTarget {
				if proof.LockTimeoutAborted {
					execUnblockedWithTimeoutRestore(ctx, mConn, ps.stmt.SQL, lockRaw)
				}
				stmtExecuted = true
			}
		}
		if !stmtExecuted {
			_, _ = mConn.Exec(ctx, ps.stmt.SQL)
		}
		recordHeldLocks(heldLocks, traces[i].Locks, preExisting, inUserTx, ps.file, ps.stmt.StartLine)
	}

	if inUserTx && opts.TxMode == "single" {
		_, _ = mConn.Exec(ctx, "COMMIT")
	}

	return findings, nil
}

type cascadeTarget struct {
	rel  RelInfo
	mode string
}

func selectCascadeTargets(locks []LockRecord, preExisting map[uint32]RelInfo, minRank int) []cascadeTarget {
	best := make(map[uint32]string)
	for _, l := range locks {
		rel, ok := preExisting[l.Relation]
		if !ok || (rel.Kind != "r" && rel.Kind != "p") {
			continue
		}
		r := LockRank(l.Mode)
		if r < minRank {
			continue
		}
		if r > LockRank(best[l.Relation]) {
			best[l.Relation] = l.Mode
		}
	}
	var out []cascadeTarget
	for oid, mode := range best {
		out = append(out, cascadeTarget{rel: preExisting[oid], mode: mode})
	}
	slices.SortFunc(out, func(a, b cascadeTarget) int {
		if c := LockRank(b.mode) - LockRank(a.mode); c != 0 {
			return c
		}
		return strings.Compare(a.rel.QualifiedName(), b.rel.QualifiedName())
	})
	return out
}

func runCascadeProbe(
	ctx context.Context,
	dsn string,
	mConn, obsConn *pgx.Conn,
	ps parsedStmt,
	rel RelInfo,
	mode string,
	inUserTx bool,
	lockDur time.Duration,
	rollbackAfter bool,
	opts Options,
) (CascadeProof, []Finding) {
	proof := CascadeProof{
		Target:       rel.QualifiedName(),
		MigrationPID: int32(mConn.PgConn().PID()),
	}

	tbl := pgx.Identifier{rel.Schema, rel.Name}.Sanitize()
	role, blockerSQL := chooseBlocker(mode, tbl)
	proof.BlockerRole = role

	lConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return proof, nil
	}
	defer func() {
		_, _ = lConn.Exec(context.Background(), "ROLLBACK")
		_ = lConn.Close(context.Background())
	}()
	proof.BlockerPID = int32(lConn.PgConn().PID())

	if _, err := lConn.Exec(ctx, "BEGIN"); err != nil {
		return proof, nil
	}
	if _, err := lConn.Exec(ctx, blockerSQL); err != nil {
		return proof, nil
	}

	if inUserTx {
		_, _ = mConn.Exec(ctx, "SAVEPOINT pglocksim_p2_sp")
	}

	mDone := make(chan error, 1)
	go func() {
		_, err := mConn.Exec(ctx, ps.stmt.SQL)
		mDone <- err
	}()

	start := time.Now()
	queueDeadline := time.Now().Add(opts.ProbeTimeout)
	for !proof.MigrationQueued && time.Now().Before(queueDeadline) {
		select {
		case err := <-mDone:
			proof.WaitMs = time.Since(start).Milliseconds()
			if pgSQLState(err) == "55P03" {
				proof.LockTimeoutAborted = true
			}
			if inUserTx {
				if err != nil || rollbackAfter {
					_, _ = mConn.Exec(ctx, "ROLLBACK TO SAVEPOINT pglocksim_p2_sp")
				}
				_, _ = mConn.Exec(ctx, "RELEASE SAVEPOINT pglocksim_p2_sp")
			}
			return proof, nil
		default:
		}
		blockers, bErr := QueryBlockingPIDs(ctx, obsConn, proof.MigrationPID)
		if bErr == nil && slices.Contains(blockers, proof.BlockerPID) {
			proof.MigrationQueued = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	var findings []Finding
	if proof.MigrationQueued {
		readBlk, writeBlk, rowShareBlk := probeAgainstPID(ctx, dsn, obsConn, proof.MigrationPID, rel, opts.ProbeTimeout)
		proof.BlockedReads = readBlk
		proof.BlockedWrites = writeBlk
		proof.BlockedRowShare = rowShareBlk

		blockedDesc := formatBlockedOps(readBlk, writeBlk, rowShareBlk)
		if readBlk {
			findings = append(findings, Finding{
				RuleID:   "lock-blocks-reads",
				Severity: "error",
				File:     ps.file,
				Line:     ps.stmt.StartLine,
				Relation: rel.QualifiedName(),
				LockMode: mode,
				Message:  fmt.Sprintf("%s blocked live SELECT on %s", mode, rel.QualifiedName()),
				Fix:      "avoid ACCESS EXCLUSIVE on hot tables or split into non-blocking steps with a short lock_timeout",
				SQL:      ps.stmt.SQL,
				Evidence: fmt.Sprintf("blocker=%s(pid=%d) -> migration(pid=%d) -> SELECT", role, proof.BlockerPID, proof.MigrationPID),
			})
		}
		if writeBlk || rowShareBlk {
			findings = append(findings, Finding{
				RuleID:   "lock-blocks-writes",
				Severity: "error",
				File:     ps.file,
				Line:     ps.stmt.StartLine,
				Relation: rel.QualifiedName(),
				LockMode: mode,
				Message:  fmt.Sprintf("%s blocked live %s on %s", mode, formatBlockedOps(false, writeBlk, rowShareBlk), rel.QualifiedName()),
				Fix:      "use CONCURRENTLY (for indexes) or NOT VALID + VALIDATE CONSTRAINT to keep writes flowing",
				SQL:      ps.stmt.SQL,
				Evidence: fmt.Sprintf("blocker=%s(pid=%d) -> migration(pid=%d) -> %s", role, proof.BlockerPID, proof.MigrationPID, formatBlockedOps(false, writeBlk, rowShareBlk)),
			})
		}
		if readBlk || writeBlk || rowShareBlk {
			findings = append(findings, Finding{
				RuleID:   "lock-queue-cascade",
				Severity: "error",
				File:     ps.file,
				Line:     ps.stmt.StartLine,
				Relation: rel.QualifiedName(),
				LockMode: mode,
				Message:  fmt.Sprintf("lock queue cascaded behind %s on %s: %s queued behind migration", role, rel.QualifiedName(), blockedDesc),
				Fix:      "set a short lock_timeout and retry so queued DDL cannot stall incoming app queries behind a long transaction",
				SQL:      ps.stmt.SQL,
				Evidence: fmt.Sprintf("%s(pid=%d) -> migration(pid=%d) -> [%s]", role, proof.BlockerPID, proof.MigrationPID, blockedDesc),
			})
		}
	}

	// If migration configured a short lock_timeout, keep L held briefly to prove 55P03 abort.
	if lockDur > 0 && lockDur <= opts.VerifyLockTimeout {
		wait := lockDur + 400*time.Millisecond
		select {
		case err := <-mDone:
			proof.WaitMs = time.Since(start).Milliseconds()
			if pgSQLState(err) == "55P03" {
				proof.LockTimeoutAborted = true
			}
			if inUserTx {
				if err != nil || rollbackAfter {
					_, _ = mConn.Exec(ctx, "ROLLBACK TO SAVEPOINT pglocksim_p2_sp")
				}
				_, _ = mConn.Exec(ctx, "RELEASE SAVEPOINT pglocksim_p2_sp")
			}
			return proof, findings
		case <-time.After(wait):
		}
	}

	// Release L so M finishes cleanly.
	_, _ = lConn.Exec(context.Background(), "ROLLBACK")
	err = <-mDone
	proof.WaitMs = time.Since(start).Milliseconds()
	if pgSQLState(err) == "55P03" {
		proof.LockTimeoutAborted = true
	}
	if inUserTx {
		if err != nil || rollbackAfter {
			_, _ = mConn.Exec(ctx, "ROLLBACK TO SAVEPOINT pglocksim_p2_sp")
		}
		_, _ = mConn.Exec(ctx, "RELEASE SAVEPOINT pglocksim_p2_sp")
	}
	return proof, findings
}

func chooseBlocker(mode, quotedTbl string) (role, sql string) {
	switch mode {
	case "AccessExclusiveLock":
		return "long_reader", "SELECT 1 FROM " + quotedTbl + " LIMIT 1"
	case "ExclusiveLock":
		return "row_locker", "SELECT 1 FROM " + quotedTbl + " WHERE false FOR UPDATE"
	default:
		return "long_writer", "DELETE FROM " + quotedTbl + " WHERE false"
	}
}

func probeAgainstPID(ctx context.Context, dsn string, obsConn *pgx.Conn, targetPID int32, rel RelInfo, timeout time.Duration) (readBlk, writeBlk, rowShareBlk bool) {
	tbl := pgx.Identifier{rel.Schema, rel.Name}.Sanitize()
	type probeSpec struct {
		name string
		sql  string
	}
	specs := []probeSpec{
		{name: "read", sql: "SELECT 1 FROM " + tbl + " LIMIT 1"},
		{name: "write", sql: "BEGIN; DELETE FROM " + tbl + " WHERE false; ROLLBACK;"},
		{name: "rowshare", sql: "BEGIN; SELECT 1 FROM " + tbl + " WHERE false FOR UPDATE; ROLLBACK;"},
	}

	type probeState struct {
		name    string
		pid     int32
		done    chan struct{}
		blocked bool
	}

	states := make([]*probeState, 0, len(specs))
	conns := make([]*pgx.Conn, 0, len(specs))
	for _, sp := range specs {
		c, err := connectSimple(ctx, dsn)
		if err != nil {
			continue
		}
		conns = append(conns, c)
		ps := &probeState{
			name: sp.name,
			pid:  int32(c.PgConn().PID()),
			done: make(chan struct{}),
		}
		states = append(states, ps)
		query := sp.sql
		go func(conn *pgx.Conn, ch chan struct{}, q string) {
			defer close(ch)
			pCtx, cancel := context.WithTimeout(ctx, timeout+200*time.Millisecond)
			defer cancel()
			_, _ = conn.Exec(pCtx, q)
		}(c, ps.done, query)
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		allResolved := true
		for _, ps := range states {
			if ps.blocked {
				continue
			}
			select {
			case <-ps.done:
				continue
			default:
			}
			allResolved = false
			blockers, err := QueryBlockingPIDs(ctx, obsConn, ps.pid)
			if err == nil && slices.Contains(blockers, targetPID) {
				ps.blocked = true
			}
		}
		if allResolved {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Cancel any still-running probes before closing connections so Close returns immediately.
	for i, ps := range states {
		select {
		case <-ps.done:
		default:
			_, _ = obsConn.Exec(context.Background(), "SELECT pg_cancel_backend($1)", ps.pid)
			<-ps.done
		}
		_ = conns[i].Close(context.Background())

		switch ps.name {
		case "read":
			readBlk = ps.blocked
		case "write":
			writeBlk = ps.blocked
		case "rowshare":
			rowShareBlk = ps.blocked
		}
	}
	return readBlk, writeBlk, rowShareBlk
}

func startLockObserver(ctx context.Context, obsConn *pgx.Conn, pid int32, interval time.Duration) (stop func() []LockRecord, wait func()) {
	var mu sync.Mutex
	seen := make(map[lockKey]LockRecord)
	doneCh := make(chan struct{})
	stopCh := make(chan struct{})

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			locks, err := QueryPIDLocks(ctx, obsConn, pid)
			if err == nil {
				mu.Lock()
				for _, l := range locks {
					seen[lockKey{rel: l.Relation, mode: l.Mode}] = l
				}
				mu.Unlock()
			}
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	stop = func() []LockRecord {
		close(stopCh)
		<-doneCh
		mu.Lock()
		defer mu.Unlock()
		out := make([]LockRecord, 0, len(seen))
		for _, l := range seen {
			out = append(out, l)
		}
		return out
	}
	wait = func() { <-doneCh }
	return stop, wait
}

func detectRewrites(before, after, preExisting map[uint32]RelInfo) []RewriteRecord {
	var out []RewriteRecord
	for oid, oldRel := range preExisting {
		bRel, bOK := before[oid]
		aRel, aOK := after[oid]
		if !bOK || !aOK {
			continue
		}
		if bRel.Relfilenode != 0 && aRel.Relfilenode != 0 && bRel.Relfilenode != aRel.Relfilenode {
			kind := "table"
			if oldRel.Kind == "i" {
				kind = "index"
			}
			out = append(out, RewriteRecord{
				Relation:       aRel.QualifiedName(),
				Kind:           kind,
				OldRelfilenode: bRel.Relfilenode,
				NewRelfilenode: aRel.Relfilenode,
			})
		}
		if bRel.ToastRelfilenode != 0 && aRel.ToastRelfilenode != 0 && bRel.ToastRelfilenode != aRel.ToastRelfilenode {
			out = append(out, RewriteRecord{
				Relation:       aRel.QualifiedName() + " (TOAST)",
				Kind:           "toast",
				OldRelfilenode: bRel.ToastRelfilenode,
				NewRelfilenode: aRel.ToastRelfilenode,
			})
		}
	}
	slices.SortFunc(out, func(a, b RewriteRecord) int {
		return strings.Compare(a.Relation, b.Relation)
	})
	return out
}

func detectConstraintsAndFKs(
	ps parsedStmt,
	beforeCons, afterCons ConstraintSnapshot,
	beforeStats, afterStats map[uint32]TableStats,
	preExisting map[uint32]RelInfo,
	locks []LockRecord,
) (hasScan bool, scanFindings []Finding, fkFindings []Finding) {
	scanReported := make(map[uint32]bool)

	for oid, con := range afterCons.Constraints {
		prev, existed := beforeCons.Constraints[oid]
		rel, isPre := preExisting[con.RelOID]
		if !isPre {
			continue
		}

		// Newly added validated CHECK/FK, or existing constraint validated via VALIDATE CONSTRAINT.
		// VALIDATE CONSTRAINT uses ShareUpdateExclusiveLock (non-blocking), so only flag
		// full-table-validation-scan when a strong lock (>= ShareRowExclusiveLock) is held.
		maxMode := maxLockOnOID(locks, con.RelOID)
		if (con.Type == "c" || con.Type == "f") && con.Validated && (!existed || !prev.Validated) {
			if LockRank(maxMode) >= LockRank("ShareRowExclusiveLock") && !scanReported[con.RelOID] {
				scanReported[con.RelOID] = true
				hasScan = true
				ev := fmt.Sprintf("constraint=%s contype=%s validated=true", con.Name, con.Type)
				if delta := afterStats[con.RelOID].SeqTupRead - beforeStats[con.RelOID].SeqTupRead; delta > 0 {
					ev += fmt.Sprintf(" seq_tup_read_delta=%d", delta)
				}
				scanFindings = append(scanFindings, Finding{
					RuleID:   "full-table-validation-scan",
					Severity: "warn",
					File:     ps.file,
					Line:     ps.stmt.StartLine,
					Relation: rel.QualifiedName(),
					LockMode: maxMode,
					Message:  fmt.Sprintf("constraint %q validated inline under %s", con.Name, maxMode),
					Fix:      "add the constraint with NOT VALID, then run VALIDATE CONSTRAINT in a separate migration",
					SQL:      ps.stmt.SQL,
					Evidence: ev,
				})
			}
		}

		// Implicit FK parent lock detection.
		if con.Type == "f" && !existed && con.RefRelOID != 0 && con.RefRelOID != con.RelOID {
			parentRel, parentPre := preExisting[con.RefRelOID]
			if parentPre {
				parentMode := maxLockOnOID(locks, con.RefRelOID)
				if LockRank(parentMode) >= LockRank("ShareRowExclusiveLock") {
					fkFindings = append(fkFindings, Finding{
						RuleID:   "fk-target-lock",
						Severity: "warn",
						File:     ps.file,
						Line:     ps.stmt.StartLine,
						Relation: parentRel.QualifiedName(),
						LockMode: parentMode,
						Message:  fmt.Sprintf("FOREIGN KEY %q acquired %s on referenced parent table %s", con.Name, parentMode, parentRel.QualifiedName()),
						Fix:      "add the foreign key NOT VALID first, keep lock_timeout short, then VALIDATE CONSTRAINT",
						SQL:      ps.stmt.SQL,
						Evidence: fmt.Sprintf("child=%s parent=%s", rel.QualifiedName(), parentRel.QualifiedName()),
					})
				}
			}
		}
	}

	// SET NOT NULL check (deduplicated per relation so PG 18 contype='n' never double-fires).
	for key, afterCol := range afterCons.Columns {
		beforeCol, existed := beforeCons.Columns[key]
		if !existed || beforeCol.NotNull || !afterCol.NotNull {
			continue
		}
		rel, isPre := preExisting[key.RelOID]
		if !isPre || scanReported[key.RelOID] {
			continue
		}
		maxMode := maxLockOnOID(locks, key.RelOID)
		if LockRank(maxMode) >= LockRank("AccessExclusiveLock") {
			scanReported[key.RelOID] = true
			hasScan = true
			ev := fmt.Sprintf("column=%s attnotnull=false->true", afterCol.Name)
			if delta := afterStats[key.RelOID].SeqTupRead - beforeStats[key.RelOID].SeqTupRead; delta > 0 {
				ev += fmt.Sprintf(" seq_tup_read_delta=%d", delta)
			}
			scanFindings = append(scanFindings, Finding{
				RuleID:   "full-table-validation-scan",
				Severity: "warn",
				File:     ps.file,
				Line:     ps.stmt.StartLine,
				Relation: rel.QualifiedName(),
				LockMode: maxMode,
				Message:  fmt.Sprintf("SET NOT NULL on %q scanned table under %s", afterCol.Name, maxMode),
				Fix:      "add CHECK (col IS NOT NULL) NOT VALID, VALIDATE CONSTRAINT, then SET NOT NULL",
				SQL:      ps.stmt.SQL,
				Evidence: ev,
			})
		}
	}

	return hasScan, scanFindings, fkFindings
}

func maxLockOnOID(locks []LockRecord, oid uint32) string {
	best := ""
	for _, l := range locks {
		if l.Relation == oid && LockRank(l.Mode) > LockRank(best) {
			best = l.Mode
		}
	}
	return best
}

func maxPreExistingLock(locks []LockRecord, preExisting map[uint32]RelInfo) (rank int, mode, relName string) {
	for _, l := range locks {
		rel, ok := preExisting[l.Relation]
		if !ok {
			continue
		}
		r := LockRank(l.Mode)
		if r > rank {
			rank = r
			mode = l.Mode
			relName = rel.QualifiedName()
		}
	}
	return rank, mode, relName
}

func recordHeldLocks(held map[uint32]heldTableLock, locks []LockRecord, preExisting map[uint32]RelInfo, inUserTx bool, file string, line int) {
	if !inUserTx {
		return
	}
	for _, l := range locks {
		rel, ok := preExisting[l.Relation]
		if !ok || (rel.Kind != "r" && rel.Kind != "p") {
			continue
		}
		existing, exists := held[l.Relation]
		if !exists || LockRank(l.Mode) > LockRank(existing.maxMode) {
			held[l.Relation] = heldTableLock{
				rel:          rel,
				maxMode:      l.Mode,
				acquiredLine: line,
				acquiredFile: file,
			}
		}
	}
}

func execUnblockedWithTimeoutRestore(ctx context.Context, conn *pgx.Conn, stmtSQL, origLockTimeout string) {
	if origLockTimeout != "" && origLockTimeout != "0" {
		_, _ = conn.Exec(ctx, "SET lock_timeout = '0'")
		defer func() {
			_, _ = conn.Exec(ctx, "SET lock_timeout = '"+strings.ReplaceAll(origLockTimeout, "'", "''")+"'")
		}()
	}
	_, _ = conn.Exec(ctx, stmtSQL)
}

func dedupeLocks(in []LockRecord) []LockRecord {
	seen := make(map[lockKey]LockRecord, len(in))
	for _, l := range in {
		k := lockKey{rel: l.Relation, mode: l.Mode}
		prev, ok := seen[k]
		if !ok || (!prev.Granted && l.Granted) {
			seen[k] = l
		}
	}
	out := make([]LockRecord, 0, len(seen))
	for _, l := range seen {
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b LockRecord) int {
		if c := LockRank(b.Mode) - LockRank(a.Mode); c != 0 {
			return c
		}
		return strings.Compare(a.QualifiedName(), b.QualifiedName())
	})
	return out
}

func isDMLStatement(stmt sqllex.Statement) bool {
	if len(stmt.Tokens) == 0 || stmt.Tokens[0].Kind != sqllex.TokIdent {
		return false
	}
	switch stmt.Tokens[0].Lower {
	case "insert", "update", "delete", "merge":
		return true
	}
	return false
}

func formatBlockedOps(readBlk, writeBlk, rowShareBlk bool) string {
	var parts []string
	if readBlk {
		parts = append(parts, "SELECT")
	}
	if writeBlk {
		parts = append(parts, "WRITE")
	}
	if rowShareBlk {
		parts = append(parts, "FOR UPDATE")
	}
	return strings.Join(parts, ", ")
}

func pgSQLState(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
