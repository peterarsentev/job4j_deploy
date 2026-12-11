package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func signedRequest(secret []byte, delivery, event, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(body))
	req.SetPathValue("owner", "example")
	req.SetPathValue("repository", "app")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-GitHub-Event", event)
	return req
}

func pushBody(ref, sha, repository string, deleted bool) string {
	return fmt.Sprintf(`{"ref":%q,"after":%q,"repository":{"full_name":%q},"deleted":%t}`, ref, sha, repository, deleted)
}

func TestWebhookQueueSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	db, dsn := testPostgres(t)
	project := testProject(t, db, config{})
	root := []byte("test-secret")
	secret := []byte(projectSecret(root, project.GitHubRepo))
	handle := webhook(db, root)
	sha := strings.Repeat("a", 40)
	push := pushBody(mainRef, sha, project.GitHubRepo, false)

	for _, tt := range []struct {
		name, delivery, event, body string
		validSignature              bool
		status                      int
	}{
		{"unverified", "push", "push", push, false, 401},
		{"accepted", "push", "push", push, true, 202},
		{"redelivery", "push", "push", push, true, 204},
		{"ping", "ping", "ping", `{}`, true, 204},
		{"other branch", "branch", "push", pushBody("refs/heads/dev", sha, project.GitHubRepo, false), true, 204},
		{"tag", "tag", "push", pushBody("refs/tags/main", sha, project.GitHubRepo, false), true, 204},
		{"deleted branch", "deleted", "push", pushBody(mainRef, strings.Repeat("0", 40), project.GitHubRepo, true), true, 204},
		{"other repo", "repo", "push", pushBody(mainRef, sha, "example/other", false), true, 204},
		{"invalid SHA", "bad-sha", "push", pushBody(mainRef, "main", project.GitHubRepo, false), true, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := signedRequest(secret, tt.delivery, tt.event, tt.body)
			if !tt.validSignature {
				req.Header.Del("X-Hub-Signature-256")
			}
			response := httptest.NewRecorder()
			handle(response, req)
			if response.Code != tt.status {
				t.Fatalf("got %d, want %d", response.Code, tt.status)
			}
		})
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openStore(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	next, ok, err := reopened.claim(ctx)
	if err != nil || !ok || next.SHA != sha || next.ProjectID != project.ID {
		t.Fatalf("claim got %+v, %t, %v", next, ok, err)
	}
	if next, ok, err := reopened.claim(ctx); err != nil || ok {
		t.Fatalf("unexpected second claim: %+v, %t, %v", next, ok, err)
	}
}
