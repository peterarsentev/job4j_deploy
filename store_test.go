package main

import (
	"context"
	"strings"
	"testing"
)

func TestDataDirectoryHasOneWorker(t *testing.T) {
	db, _ := testPostgres(t)
	ctx := context.Background()
	unlock, err := db.lockWorker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if secondUnlock, err := db.lockWorker(ctx); err == nil {
		secondUnlock()
		unlock()
		t.Fatal("data directory accepted a second worker")
	}
	unlock()
	unlock, err = db.lockWorker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestInterruptedBuildReturnsToQueue(t *testing.T) {
	ctx := context.Background()
	db, _ := testPostgres(t)
	project := testProject(t, db, config{})
	sha := strings.Repeat("a", 40)
	if _, err := db.accept(ctx, "interrupted", sha, project.ID); err != nil {
		t.Fatal(err)
	}
	first, ok, err := db.claim(ctx)
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	if err := db.stage(ctx, first.ID, "build"); err != nil {
		t.Fatal(err)
	}
	if err := processNext(ctx, db, serverConfig{}); err != nil {
		t.Fatal(err)
	}
	second, ok, err := db.claim(ctx)
	if err != nil || !ok || second.ID != first.ID || second.SHA != sha || second.Stage != "checkout" {
		t.Fatalf("requeued job: %+v, %v, %v", second, ok, err)
	}
}
