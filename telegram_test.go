package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTelegramRetrySurvivesReopen(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || r.Method != http.MethodPost ||
			payload["chat_id"] != "123" || !strings.Contains(payload["text"], "previous images restored") {
			t.Errorf("unexpected Telegram request: %s %v %v", r.Method, payload, err)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"ok":false,"error_code":429,"parameters":{"retry_after":15}}`))
			return
		}
		w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()
	ctx := context.Background()
	db, dsn := testPostgres(t)
	project := testProject(t, db, config{})
	if _, err := db.accept(ctx, "release", strings.Repeat("a", 40), project.ID); err != nil {
		t.Fatal(err)
	}
	next, ok, err := db.claim(ctx)
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	cfg := config{ComposeProject: "sample", TelegramChat: "123"}
	if err := db.finish(next, cfg, outcome{status: "failed", detail: "startup error", rollback: "previous images restored and healthy"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := sendNextNotification(ctx, db, server.Client(), server.URL, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openStore(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, delay := range []time.Duration{10 * time.Second, 16 * time.Second, time.Minute} {
		if err := sendNextNotification(ctx, reopened, server.Client(), server.URL, now.Add(delay)); err != nil {
			t.Fatal(err)
		}
	}
	var state, status string
	var tries int
	err = reopened.QueryRow("SELECT n.state, n.attempts, j.status FROM notifications n JOIN jobs j ON j.id = n.job_id").
		Scan(&state, &tries, &status)
	if err != nil || state != "sent" || tries != 2 || calls.Load() != 2 || status != "failed" {
		t.Fatalf("notification %s (%d attempts, %d calls), job %s: %v", state, tries, calls.Load(), status, err)
	}
}
