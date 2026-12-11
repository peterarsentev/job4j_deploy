package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDockerRelease(t *testing.T) {
	if os.Getenv("JOB4J_DOCKER_TEST") != "1" {
		t.Skip("set JOB4J_DOCKER_TEST=1 to run against Docker and Compose")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	root := t.TempDir()
	command := func(dir, name string, args ...string) string {
		t.Helper()
		out, err := runCommand(ctx, 90*time.Second, os.Stderr, dir, "", true, name, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	command(root, "docker", "version", "--format", "{{.Server.Version}}")
	repo := filepath.Join(root, "source")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	command(repo, "git", "init", "-b", "main")
	dockerfile := filepath.Join(repo, "Dockerfile")
	apiDockerfile := filepath.Join(repo, "Dockerfile.api")
	fixture := "FROM busybox:1.37 AS build\nCOPY message /index.html\n" +
		"FROM busybox:1.37\nCOPY --from=build /index.html /www/index.html\n" +
		"CMD [\"httpd\", \"-f\", \"-p\", \"8080\", \"-h\", \"/www\"]\n"
	write(dockerfile, fixture)
	write(apiDockerfile, fixture+"LABEL smoke.component=api\n")
	write(filepath.Join(repo, ".dockerignore"), ".git\n")
	message := "job4j-deploy-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	write(filepath.Join(repo, "message"), message)
	commit := func() string {
		command(repo, "git", "add", ".")
		command(repo, "git", "-c", "user.name=Smoke test", "-c", "user.email=smoke@example.invalid", "commit", "-m", "fixture")
		return command(repo, "git", "rev-parse", "HEAD")
	}
	sha := commit()
	var addresses []string
	var listeners []net.Listener
	for range 2 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		listeners = append(listeners, listener)
		addresses = append(addresses, listener.Addr().String())
	}
	// Release the listeners once both Compose ports were selected.
	for _, listener := range listeners {
		listener.Close()
	}
	compose := filepath.Join(root, "compose.yaml")
	write(compose, "services:\n  web:\n    image: ${DEPLOY_IMAGE_WEB:?required}\n    ports: ['"+addresses[0]+":8080']\n"+
		"  api:\n    image: ${DEPLOY_IMAGE_API:?required}\n    ports: ['"+addresses[1]+":8080']\n")
	host := serverConfig{DataDir: root, ComposeDir: root, BuildBuilder: os.Getenv("JOB4J_TEST_BUILD_BUILDER")}
	cfg := config{
		GitURL: repo, ComposeFile: filepath.Base(compose), ComposeProject: message, RollbackSafe: true, ReadySeconds: 5,
		Targets: []target{
			{Dockerfile: "Dockerfile", BuildContext: ".", Image: message + "-web", ImageEnv: "DEPLOY_IMAGE_WEB", Service: "web", HealthURL: "http://" + addresses[0] + "/"},
			{Dockerfile: "Dockerfile.api", BuildContext: ".", Image: message + "-api", ImageEnv: "DEPLOY_IMAGE_API", Service: "api", HealthURL: "http://" + addresses[1] + "/"},
		},
	}
	defer func() {
		cleanup := context.Background()
		if _, err := runWithEnv(cleanup, time.Minute, os.Stderr, root, []string{
			"DEPLOY_IMAGE_WEB=" + cfg.Targets[0].Image + ":" + sha, "DEPLOY_IMAGE_API=" + cfg.Targets[1].Image + ":" + sha,
		}, false, "docker",
			"compose", "--project-name", cfg.ComposeProject, "--file", compose, "down"); err != nil {
			t.Log(err)
		}
		for _, target := range cfg.Targets {
			refs, err := runCommand(cleanup, time.Minute, os.Stderr, root, "", true, "docker",
				"image", "ls", "--filter", "reference="+target.Image+":*", "--format", "{{.Repository}}:{{.Tag}}")
			if err != nil {
				t.Log(err)
			}
			for _, ref := range strings.Fields(refs) {
				if _, err := runCommand(cleanup, time.Minute, os.Stderr, root, "", false, "docker", "image", "rm", "--", ref); err != nil {
					t.Log(err)
				}
			}
		}
	}()
	if err := os.Mkdir(filepath.Join(root, "logs"), 0700); err != nil {
		t.Fatal(err)
	}
	db, dsn := testPostgres(t)
	cfg = testProject(t, db, cfg)
	defer func() { db.Close() }()
	rootSecret := []byte("test-secret")
	secret := []byte(projectSecret(rootSecret, cfg.GitHubRepo))
	handle := webhook(db, rootSecret)
	startWorker := func(db *store) func() {
		workerContext, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			work(workerContext, db, host)
		}()
		return func() { stop(); <-done }
	}
	stopWorker := startWorker(db)
	defer func() { stopWorker() }()
	waitJob := func(delivery, revision, wantStatus string) string {
		t.Helper()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			var id int64
			var sha, status, detail string
			err := db.QueryRowContext(ctx, "SELECT id, sha, status, detail FROM jobs WHERE delivery_id = $1", delivery).
				Scan(&id, &sha, &status, &detail)
			if err != nil || sha != revision {
				t.Fatalf("job revision %q, want %q: %v", sha, revision, err)
			}
			if status == wantStatus {
				return detail
			}
			if status != "running" && status != "queued" {
				output, _ := os.ReadFile(filepath.Join(root, "logs", strconv.FormatInt(id, 10)+".log"))
				t.Fatalf("status %s, want %s: %s\n%s", status, wantStatus, detail, output)
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	releaseCommit := func(delivery, revision, wantStatus string) string {
		t.Helper()
		response := httptest.NewRecorder()
		handle(response, signedRequest(secret, delivery, "push", pushBody(mainRef, revision, cfg.GitHubRepo, false)))
		if response.Code != http.StatusAccepted {
			t.Fatalf("delivery returned %d", response.Code)
		}
		return waitJob(delivery, revision, wantStatus)
	}
	checkResponse := func() {
		t.Helper()
		client := &http.Client{Timeout: 5 * time.Second}
		for _, target := range cfg.Targets {
			response, err := client.Get(target.HealthURL)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != 200 || strings.TrimSpace(string(body)) != message {
				t.Fatalf("%s returned %d %q %v", target.Service, response.StatusCode, body, err)
			}
		}
	}
	releaseCommit("valid", sha, "succeeded")
	checkResponse()
	stopWorker()
	if _, err := db.Exec("UPDATE jobs SET status = 'running', stage = 'healthcheck' WHERE delivery_id = 'valid'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openStore(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	handle = webhook(db, rootSecret)
	stopWorker = startWorker(db)
	waitJob("valid", sha, "succeeded")
	checkResponse()

	write(filepath.Join(repo, "message"), "new release")
	write(apiDockerfile, "INVALID dockerfile\n")
	broken := commit()
	releaseCommit("stale", sha, "skipped")
	releaseCommit("broken", broken, "failed")
	checkResponse()

	write(apiDockerfile, fixture+"CMD [\"false\"]\n")
	unhealthy := commit()
	detail := releaseCommit("rollback", unhealthy, "failed")
	if !strings.Contains(detail, "previous images restored and healthy") {
		t.Fatalf("unexpected rollback: %s", detail)
	}
	checkResponse()
}
