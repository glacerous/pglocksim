// Package pgcluster manages ephemeral local PostgreSQL clusters and template
// database cloning for isolated migration lock simulations.
package pgcluster

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Options configures an ephemeral PostgreSQL cluster.
type Options struct {
	// PGBinDir optionally specifies the directory containing initdb and pg_ctl.
	PGBinDir string
	// WorkDir is the parent directory for the temp cluster (defaults to os.TempDir()).
	WorkDir string
}

// Cluster represents a running ephemeral PostgreSQL instance.
type Cluster struct {
	AdminDSN string
	DataDir  string
	RootDir  string
	Port     int
	pgCtlBin string
}

// StartEphemeral initializes and starts a temporary loopback PostgreSQL cluster.
func StartEphemeral(opts Options) (*Cluster, error) {
	initdbBin, err := resolveBin(opts.PGBinDir, "initdb")
	if err != nil {
		return nil, err
	}
	pgCtlBin, err := resolveBin(opts.PGBinDir, "pg_ctl")
	if err != nil {
		return nil, err
	}

	baseDir := opts.WorkDir
	if baseDir == "" {
		baseDir = os.TempDir()
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, fmt.Errorf("create work dir %q: %w", baseDir, err)
	}
	rootDir, err := os.MkdirTemp(baseDir, "pglocksim-pg-*")
	if err != nil {
		return nil, fmt.Errorf("create temp cluster dir: %w", err)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		_ = os.RemoveAll(rootDir)
		return nil, fmt.Errorf("abs cluster dir: %w", err)
	}
	dataDir := filepath.Join(absRoot, "data")

	initLog := filepath.Join(absRoot, "initdb.log")
	f, err := os.Create(initLog)
	if err != nil {
		_ = os.RemoveAll(absRoot)
		return nil, fmt.Errorf("create initdb log: %w", err)
	}
	initCmd := exec.Command(initdbBin, "-A", "trust", "-U", "postgres", "--no-locale", "-E", "UTF8", "-D", dataDir)
	initCmd.Stdout = f
	initCmd.Stderr = f
	initErr := initCmd.Run()
	_ = f.Close()
	if initErr != nil {
		out, _ := os.ReadFile(initLog)
		_ = os.RemoveAll(absRoot)
		return nil, fmt.Errorf("initdb failed: %w\n%s", initErr, string(out))
	}

	port, err := freeTCPPort()
	if err != nil {
		_ = os.RemoveAll(absRoot)
		return nil, err
	}

	pgLog := filepath.Join(absRoot, "postgres.log")
	pgOpts := fmt.Sprintf(
		"-p %d -h 127.0.0.1 -k %s -c fsync=off -c synchronous_commit=off -c full_page_writes=off -c max_connections=64",
		port, absRoot,
	)
	startCmd := exec.Command(pgCtlBin, "-D", dataDir, "-l", pgLog, "-o", pgOpts, "start")
	// Leave Stdout/Stderr nil so postgres.exe never inherits Go test pipes on Windows.
	startCmd.Stdout = nil
	startCmd.Stderr = nil
	if err := startCmd.Run(); err != nil {
		out, _ := os.ReadFile(pgLog)
		_ = os.RemoveAll(absRoot)
		return nil, fmt.Errorf("pg_ctl start failed: %w\n%s", err, string(out))
	}

	return &Cluster{
		AdminDSN: fmt.Sprintf("postgres://postgres@127.0.0.1:%d/postgres?sslmode=disable", port),
		DataDir:  dataDir,
		RootDir:  absRoot,
		Port:     port,
		pgCtlBin: pgCtlBin,
	}, nil
}

// Close stops the ephemeral PostgreSQL cluster immediately and removes its files.
func (c *Cluster) Close() error {
	if c == nil {
		return nil
	}
	stopCmd := exec.Command(c.pgCtlBin, "-D", c.DataDir, "-m", "immediate", "stop")
	stopCmd.Stdout = nil
	stopCmd.Stderr = nil
	stopErr := stopCmd.Run()
	rmErr := os.RemoveAll(c.RootDir)
	if stopErr != nil {
		return stopErr
	}
	return rmErr
}

// CreateDB creates a new empty database via adminDSN and returns its rewritten DSN.
func CreateDB(ctx context.Context, adminDSN, dbName string) (string, error) {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return "", fmt.Errorf("connect admin db: %w", err)
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		return "", fmt.Errorf("create database %q: %w", dbName, err)
	}
	return ReplaceDBName(adminDSN, dbName)
}

// CloneDB terminates any lingering connections to templateDB, waits until it is idle,
// creates targetDB from templateDB, and returns targetDB's DSN.
func CloneDB(ctx context.Context, adminDSN, templateDB, targetDB string) (string, error) {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return "", fmt.Errorf("connect admin db: %w", err)
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, `
		SELECT pg_terminate_backend(pid)
		FROM pg_stat_activity
		WHERE datname = $1 AND pid <> pg_backend_pid()
	`, templateDB); err != nil {
		return "", fmt.Errorf("terminate template connections: %w", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		var count int
		if err := conn.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_stat_activity
			WHERE datname = $1 AND pid <> pg_backend_pid()
		`, templateDB).Scan(&count); err != nil {
			return "", fmt.Errorf("check template activity: %w", err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("template database %q still has %d active connection(s)", templateDB, count)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}

	q := fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s",
		pgx.Identifier{targetDB}.Sanitize(),
		pgx.Identifier{templateDB}.Sanitize(),
	)
	if _, err := conn.Exec(ctx, q); err != nil {
		return "", fmt.Errorf("clone database %q from %q: %w", targetDB, templateDB, err)
	}
	return ReplaceDBName(adminDSN, targetDB)
}

// DropDB drops dbName forcibly if it exists.
func DropDB(ctx context.Context, adminDSN, dbName string) error {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("connect admin db: %w", err)
	}
	defer conn.Close(ctx)

	q := "DROP DATABASE IF EXISTS " + pgx.Identifier{dbName}.Sanitize() + " WITH (FORCE)"
	if _, err := conn.Exec(ctx, q); err != nil {
		return fmt.Errorf("drop database %q: %w", dbName, err)
	}
	return nil
}

// ReplaceDBName rewrites the database name in a postgres:// or postgresql:// DSN.
func ReplaceDBName(dsn, dbName string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse dsn: %w", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return "", fmt.Errorf("unsupported dsn scheme %q (use postgres:// or postgresql://)", u.Scheme)
	}
	u.Path = "/" + dbName
	return u.String(), nil
}

// RedactDSN masks any password present in a PostgreSQL DSN for safe logging.
func RedactDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return dsn
	}
	if _, hasPw := u.User.Password(); !hasPw {
		return dsn
	}
	u.User = url.UserPassword(u.User.Username(), "REDACTED")
	return u.String()
}

func resolveBin(binDir, name string) (string, error) {
	if binDir != "" {
		candidates := []string{name, name + ".exe"}
		for _, c := range candidates {
			p := filepath.Join(binDir, c)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p, nil
			}
		}
		return "", fmt.Errorf("%s not found in %q", name, binDir)
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found in PATH (pass --pg-bin or --dsn): %w", name, err)
	}
	return p, nil
}

func freeTCPPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find free port: %w", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// IsValidIdentifier checks whether s is a safe ASCII identifier fragment for temp DB names.
func IsValidIdentifier(s string) bool {
	return s != "" && !strings.ContainsAny(s, "\"\x00")
}
