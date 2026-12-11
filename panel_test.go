package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPanelServesOnlyBuiltAssets(t *testing.T) {
	dir := t.TempDir()
	for _, file := range []string{"index.html", "app.js", "app.css", "config.json"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	registerPanel(mux, nil, serverConfig{UIDir: dir}, "local-test", nil)
	for route, status := range map[string]int{"/": 200, "/app.js?v=test": 200, "/app.css?v=test": 200, "/config.json": 404} {
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, httptest.NewRequest("GET", route, nil))
		if out.Code != status {
			t.Fatalf("%s: got %d, want %d", route, out.Code, status)
		}
		if status == http.StatusOK && out.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: expected cache revalidation", route)
		}
	}
}

func TestPanelRegistersIndependentRepositories(t *testing.T) {
	db, _ := testPostgres(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	host := serverConfig{ComposeDir: dir, DataDir: dir, UIDir: dir, PublicURL: "https://job4j.ru/deploy"}
	root := []byte("test-secret")
	token := "test-operator-token-local-only"
	mux := http.NewServeMux()
	registerPanel(mux, db, host, token, root)
	mux.HandleFunc("POST /webhooks/github/{owner}/{repository}", webhook(db, root))
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, out.Code, out.Body.String())
		}
		return out.Body.Bytes()
	}
	denied := httptest.NewRecorder()
	mux.ServeHTTP(denied, httptest.NewRequest("GET", "/api/projects", nil))
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("unprotected projects: %d", denied.Code)
	}
	var projects []config
	for _, name := range []string{"tracker", "journal"} {
		body, err := json.Marshal(config{
			GitHubRepo: "Example/" + name, Enabled: true, ComposeFile: "compose.yaml", ComposeProject: name,
			Targets: []target{{Image: name, Service: "web", HealthURL: "http://localhost:9000/"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var saved config
		if err := json.Unmarshal(request("POST", "/api/projects", string(body), http.StatusOK), &saved); err != nil {
			t.Fatal(err)
		}
		projects = append(projects, saved)
	}
	sha := strings.Repeat("a", 40)
	first, second := projects[0], projects[1]
	firstAPI := "/api/projects/" + strconv.FormatInt(first.ID, 10)
	secondAPI := "/api/projects/" + strconv.FormatInt(second.ID, 10)
	var hook map[string]string
	if err := json.Unmarshal(request("GET", firstAPI+"/webhook", "", http.StatusOK), &hook); err != nil {
		t.Fatal(err)
	}
	if hook["url"] != host.PublicURL+hook["path"] || hook["secret"] == projectSecret(root, second.GitHubRepo) {
		t.Fatalf("invalid webhook setup")
	}
	push := signedRequest([]byte(hook["secret"]), "push", "push", pushBody(mainRef, sha, first.GitHubRepo, false))
	push.URL.Path = hook["path"]
	received := httptest.NewRecorder()
	mux.ServeHTTP(received, push)
	if received.Code != http.StatusAccepted {
		t.Fatalf("push: %d %s", received.Code, received.Body.String())
	}
	if !strings.Contains(string(request("GET", firstAPI+"/jobs", "", http.StatusOK)), sha) ||
		strings.TrimSpace(string(request("GET", secondAPI+"/jobs", "", http.StatusOK))) != "[]" {
		t.Fatal("job attributed to wrong project")
	}
}
