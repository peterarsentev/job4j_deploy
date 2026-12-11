package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManualProjectAndRunEndpoint(t *testing.T) {
	db, _ := testPostgres(t)
	mux := http.NewServeMux()
	registerPanel(mux, db, serverConfig{DataDir: t.TempDir()}, "test-token", nil)
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	request("POST", "/api/projects", `{"name":"CodeShare","repository_ssh":"https://github.com/job4j/job4j_codeshare"}`, 400)
	var project config
	body := request("POST", "/api/projects", `{"name":"CodeShare","repository_ssh":"git@github.com:job4j/job4j_codeshare.git"}`, 200)
	if err := json.Unmarshal(body, &project); err != nil {
		t.Fatal(err)
	}
	if project.Name != "CodeShare" || project.GitHubRepo != "job4j/job4j_codeshare" || project.ComposeFile != "" {
		t.Fatalf("unexpected project: %+v", project)
	}
	path := fmt.Sprintf("/api/projects/%d", project.ID)
	if _, err := db.Exec("ALTER TABLE jobs ALTER COLUMN delivery_id SET NOT NULL"); err != nil {
		t.Fatal(err)
	}
	stale := request("POST", path+"/run", "", 409)
	if !strings.Contains(string(stale), "jobs.delivery_id") {
		t.Fatalf("expected a stale schema diagnostic: %s", stale)
	}
	if _, err := db.Exec("ALTER TABLE jobs ALTER COLUMN delivery_id DROP NOT NULL"); err != nil {
		t.Fatal(err)
	}
	first := request("POST", path+"/run", "", 202)
	if second := request("POST", path+"/run", "", 202); string(first) != string(second) {
		t.Fatalf("duplicate run: %s vs %s", first, second)
	}
	var result map[string]int64
	if err := json.Unmarshal(first, &result); err != nil {
		t.Fatal(err)
	}
	request("GET", fmt.Sprintf("/api/jobs/%d/log?tail=1", result["job_id"]), "", 200)
	request("GET", path+"/webhook", "", 404)
	plan := deployment{Manual: true, ComposeFile: filepath.Join(t.TempDir(), "missing", "compose.yaml"), ComposeProject: project.ComposeProject}
	if err := db.savePlan(context.Background(), result["job_id"], plan); err != nil {
		t.Fatal(err)
	}
	logFailure := request("GET", path+"/logs", "", 502)
	if !strings.Contains(string(logFailure), "Docker Compose") || strings.Contains(string(logFailure), "request failed") {
		t.Fatalf("expected a Compose diagnostic: %s", logFailure)
	}
}

func TestManualComposeRunAndUpdate(t *testing.T) {
	if os.Getenv("JOB4J_DOCKER_TEST") != "1" {
		t.Skip("set JOB4J_DOCKER_TEST=1 to run against Docker and Compose")
	}
	db, _ := testPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	root := t.TempDir()
	repo := filepath.Join(root, "source")
	for _, dir := range []string{repo, filepath.Join(root, "logs")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	command := func(dir, name string, args ...string) string {
		t.Helper()
		output, err := runCommand(ctx, time.Minute, os.Stderr, dir, "", true, name, args...)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	command(repo, "git", "init", "-b", "main")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".dockerignore", ".git\n")
	write("Dockerfile", "FROM busybox:1.37\nCOPY body /www/index.html\n")
	write("compose.yaml", `services:
  web:
    build: .
    command: ["sh", "-c", "cat /www/index.html; echo; exec httpd -f -p 8080 -h /www"]
    ports: ["127.0.0.1::8080"]
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/"]
      interval: 1s
`)
	project := testProject(t, db, config{
		Name: "Manual smoke", RepositorySSH: "git@github.com:example/app.git",
		GitURL: repo, ComposeProject: fmt.Sprintf("job4j-manual-test-%d", time.Now().UnixNano()),
	})
	t.Cleanup(func() {
		cleanup := context.Background()
		if plan, err := db.latestManualPlan(cleanup, project.ID); err == nil {
			if err := plan.manualCommand(cleanup, time.Minute, os.Stderr, "down", "--rmi", "local"); err != nil {
				t.Error(err)
			}
		}
	})
	release := func(body, expected string) {
		t.Helper()
		write("body", body)
		command(repo, "git", "add", ".")
		command(repo, "git", "-c", "user.name=Smoke test", "-c", "user.email=smoke@example.invalid", "commit", "-m", body)
		sha := command(repo, "git", "rev-parse", "HEAD")
		id, err := db.enqueue(ctx, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := processNext(ctx, db, serverConfig{DataDir: root}); err != nil {
			t.Fatal(err)
		}
		var status, actualSHA string
		if err := db.QueryRow("SELECT status, sha FROM jobs WHERE id = $1", id).Scan(&status, &actualSHA); err != nil {
			t.Fatal(err)
		}
		if status != expected || actualSHA != sha {
			output, _ := os.ReadFile(filepath.Join(root, "logs", fmt.Sprintf("%d.log", id)))
			t.Fatalf("status %s, sha %s, want %s, %s\n%s", status, actualSHA, expected, sha, output)
		}
	}
	check := func(expected string) {
		t.Helper()
		plan, err := db.latestManualPlan(ctx, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		var address strings.Builder
		if err := plan.manualCommand(ctx, time.Minute, &address, "port", "web", "8080"); err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get("http://" + strings.TrimSpace(address.String()))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		payload, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || string(payload) != expected {
			t.Fatalf("container response: %s %q %v", resp.Status, payload, err)
		}
		var tail panelLogTail
		if err := plan.manualCommand(ctx, time.Minute, &tail, "logs", "--no-color", "--tail", "60"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(tail.data), expected) {
			t.Fatalf("container logs: %s", tail.data)
		}
	}
	release("version one", "succeeded")
	check("version one")
	release("version two", "succeeded")
	check("version two")
	write("Dockerfile", "INVALID Dockerfile\n")
	release("failed build", "failed")
	check("version two")
}
