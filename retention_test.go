package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogSizeAndRetention(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "logs")
	if err := os.Mkdir(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	output, err := openJobLog(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	message := []byte(strings.Repeat("x", maxJobLog+64))
	for range 2 {
		n, err := output.Write(message)
		if err != nil || n != len(message) {
			t.Fatalf("write: %d, %v", n, err)
		}
	}
	output.Close()
	info, err := os.Stat(filepath.Join(logDir, "1.log"))
	if err != nil || info.Size() != maxJobLog {
		t.Fatalf("capped log: %v, %v", info, err)
	}
	for id := 2; id <= keptLogs+3; id++ {
		if err := os.WriteFile(filepath.Join(logDir, fmt.Sprintf("%d.log", id)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	pruneLogs(dir, 1)
	entries, err := os.ReadDir(logDir)
	if err != nil || len(entries) != keptLogs {
		t.Fatalf("remaining logs: %d, %v", len(entries), err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "1.log")); err != nil {
		t.Fatalf("pruned current log: %v", err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "2.log")); !os.IsNotExist(err) {
		t.Fatalf("old log still exists: %v", err)
	}
}
