package pgcluster

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestStartEphemeralCloneAndDrop(t *testing.T) {
	workDir := filepath.Join("..", "..", ".tmp-pgtest")
	cl, err := StartEphemeral(Options{WorkDir: workDir})
	if err != nil {
		t.Fatalf("StartEphemeral: %v", err)
	}
	t.Cleanup(func() {
		if err := cl.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tplDSN, err := CreateDB(ctx, cl.AdminDSN, "tpl_test")
	if err != nil {
		t.Fatalf("CreateDB: %v", err)
	}
	t.Cleanup(func() {
		_ = DropDB(context.Background(), cl.AdminDSN, "tpl_test")
	})

	tplConn, err := pgx.Connect(ctx, tplDSN)
	if err != nil {
		t.Fatalf("connect template: %v", err)
	}
	if _, err := tplConn.Exec(ctx, "CREATE TABLE items (id int PRIMARY KEY, note text)"); err != nil {
		tplConn.Close(ctx)
		t.Fatalf("seed template: %v", err)
	}
	_ = tplConn.Close(ctx)

	cloneDSN, err := CloneDB(ctx, cl.AdminDSN, "tpl_test", "clone_test")
	if err != nil {
		t.Fatalf("CloneDB: %v", err)
	}
	t.Cleanup(func() {
		_ = DropDB(context.Background(), cl.AdminDSN, "clone_test")
	})

	cloneConn, err := pgx.Connect(ctx, cloneDSN)
	if err != nil {
		t.Fatalf("connect clone: %v", err)
	}
	defer cloneConn.Close(ctx)

	var exists bool
	if err := cloneConn.QueryRow(ctx, "SELECT to_regclass('public.items') IS NOT NULL").Scan(&exists); err != nil {
		t.Fatalf("verify cloned table: %v", err)
	}
	if !exists {
		t.Fatal("expected cloned table public.items to exist")
	}
}

func TestRedactDSN(t *testing.T) {
	in := "postgres://alice:s3cr3t@127.0.0.1:5432/app?sslmode=disable"
	got := RedactDSN(in)
	want := "postgres://alice:REDACTED@127.0.0.1:5432/app?sslmode=disable"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
