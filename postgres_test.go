package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"testing"
)

func testPostgres(t *testing.T) (*store, string) {
	t.Helper()
	dsn := os.Getenv("JOB4J_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set JOB4J_TEST_POSTGRES_DSN to run PostgreSQL integration tests")
	}
	admin, err := openStore(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("job4j_test_%x", rand.Text())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	address, err := url.Parse(dsn)
	if err != nil || address.Host == "" {
		t.Fatal("test DSN must be a PostgreSQL URL")
	}
	params := address.Query()
	params.Set("search_path", schema)
	address.RawQuery = params.Encode()
	db, err := openStore(address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db, address.String()
}

func testProject(t *testing.T, db *store, cfg config) config {
	t.Helper()
	cfg.Enabled = true
	if cfg.GitHubRepo == "" {
		cfg.GitHubRepo = "example/app"
	}
	if cfg.ComposeProject == "" {
		cfg.ComposeProject = "example-app"
	}
	cfg, err := db.saveProject(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
