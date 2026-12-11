package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type outcome struct {
	status, detail, rollback, failureStage string
}

func work(ctx context.Context, db *store, host serverConfig) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := processNext(ctx, db, host); err != nil && ctx.Err() == nil {
			log.Printf("process queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func processNext(ctx context.Context, db *store, host serverConfig) error {
	next, interrupted, err := db.interrupted(ctx)
	if err != nil {
		return err
	}
	if interrupted {
		switch next.Stage {
		case "deploy", "healthcheck", "rollback":
			return runJob(ctx, db, host, next, true)
		default:
			return db.requeue(ctx, next.ID)
		}
	}
	next, ok, err := db.claim(ctx)
	if err != nil || !ok {
		return err
	}
	return runJob(ctx, db, host, next, false)
}

func runJob(ctx context.Context, db *store, host serverConfig, next job, recovering bool) error {
	cfg, err := db.project(ctx, next.ProjectID)
	if err != nil {
		return err
	}
	cfg = host.runtime(cfg)
	out, err := openJobLog(cfg.DataDir, next.ID)
	if err != nil {
		return fmt.Errorf("open log for job %d: %w", next.ID, err)
	}
	defer out.Close()
	var result outcome
	if recovering {
		plan, err := db.plan(ctx, next.ID)
		if err != nil {
			if !errors.Is(err, errPlanMissing) {
				return err
			}
			result = outcome{status: "failed", detail: "interrupted deployment has no saved plan", rollback: "manual intervention required"}
		} else if plan.Manual {
			fmt.Fprintln(out, "Continuing an interrupted Compose start")
			result = activateManual(ctx, plan, out)
		} else {
			result = completeDeployment(ctx, db, next, plan, out, true)
		}
	} else {
		switch {
		case !cfg.Enabled:
			result = outcome{status: "skipped", detail: "project is disabled"}
		case cfg.RepositorySSH != "":
			result, err = releaseManually(ctx, db, cfg, &next, out)
		default:
			cfg, err = host.prepare(cfg)
			if err == nil {
				result, err = release(ctx, db, cfg, &next, out)
			}
		}
		if err != nil {
			result = outcome{status: "failed", detail: err.Error()}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	fmt.Fprintf(out, "Result: %s %s %s\n", result.status, result.detail, result.rollback)
	if err := db.finish(next, cfg, result); err != nil {
		return fmt.Errorf("save result for job %d: %w", next.ID, err)
	}
	log.Printf("job %d %s %s %s", next.ID, result.status, result.detail, result.rollback)
	pruneLogs(cfg.DataDir, next.ID)
	pruneImages(ctx, db, cfg, next.ProjectID, out)
	return nil
}

func release(ctx context.Context, db *store, cfg config, next *job, out io.Writer) (outcome, error) {
	if next.SHA != "" && !commitSHA.MatchString(next.SHA) {
		return outcome{}, errors.New("invalid queued commit SHA")
	}
	workspace, err := os.MkdirTemp(cfg.DataDir, "build-")
	if err != nil {
		return outcome{}, err
	}
	defer func() {
		if err := os.RemoveAll(workspace); err != nil {
			log.Printf("clean job %d workspace: %v", next.ID, err)
		}
	}()

	if _, err := runCommand(ctx, 3*time.Minute, out, workspace, "", false, "git",
		"clone", "--no-local", "--no-checkout", "--single-branch", "--branch", "main", "--", cfg.GitURL, "."); err != nil {
		return outcome{}, err
	}
	clonedHead, err := runCommand(ctx, time.Minute, out, workspace, "", true, "git",
		"rev-parse", "refs/remotes/origin/main")
	if err != nil {
		return outcome{}, err
	}
	if next.SHA == "" {
		next.SHA = clonedHead
		if err := db.revision(ctx, next.ID, next.SHA); err != nil {
			return outcome{}, err
		}
	}
	if clonedHead != next.SHA {
		return outcome{status: "skipped", detail: "main has advanced since this delivery"}, nil
	}
	if _, err := runCommand(ctx, time.Minute, out, workspace, "", false, "git", "checkout", "--detach", next.SHA); err != nil {
		return outcome{}, err
	}
	if err := db.stage(ctx, next.ID, "build"); err != nil {
		return outcome{}, err
	}

	plan := deployment{
		ComposeFile: cfg.ComposeFile, ComposeProject: cfg.ComposeProject,
		RollbackSafe: cfg.RollbackSafe, ReadyTimeout: cfg.readyTimeout(),
	}
	for _, target := range cfg.Targets {
		ref := target.Image + ":" + next.SHA
		dockerfile, err := pathInWorkspace(workspace, target.Dockerfile)
		if err != nil {
			return outcome{}, fmt.Errorf("dockerfile: %w", err)
		}
		buildContext, err := pathInWorkspace(workspace, target.BuildContext)
		if err != nil {
			return outcome{}, fmt.Errorf("build context: %w", err)
		}
		args := []string{"build"}
		if cfg.BuildBuilder != "" {
			args = []string{"buildx", "build", "--builder", cfg.BuildBuilder, "--load"}
		}
		if target.BuildTarget != "" {
			args = append(args, "--target", target.BuildTarget)
		}
		args = append(args, "--file", dockerfile, "--tag", ref, buildContext)
		fmt.Fprintf(out, "Building %s\n", ref)
		if _, err := runCommand(ctx, cfg.buildTimeout(), out, workspace, "", false, "docker", args...); err != nil {
			return outcome{}, err
		}
		id, err := runCommand(ctx, time.Minute, out, workspace, "", true, "docker", "image", "inspect", "--format", "{{.Id}}", ref)
		if err != nil {
			return outcome{}, err
		}
		if err := db.trackImage(ctx, next.ID, ref); err != nil {
			return outcome{}, err
		}
		plan.Images = append(plan.Images, releaseImage{
			Service: target.Service, ImageEnv: target.ImageEnv, HealthURL: target.HealthURL, NewRef: ref, NewID: id,
		})
	}

	if err := db.stage(ctx, next.ID, "verify_branch"); err != nil {
		return outcome{}, err
	}
	if err := plan.validate(ctx, out, false); err != nil {
		return outcome{}, err
	}
	for i := range plan.Images {
		image := &plan.Images[i]
		oldID, err := plan.runningImage(ctx, out, image.Service)
		if err != nil {
			return outcome{}, err
		}
		image.PreviousID = oldID
		if oldID == "" {
			continue
		}
		repository := strings.TrimSuffix(image.NewRef, ":"+next.SHA)
		image.PreviousRef = fmt.Sprintf("%s:job4j-rollback-%d", repository, next.ID)
		if _, err := runCommand(ctx, time.Minute, out, workspace, "", false, "docker", "image", "tag", oldID, image.PreviousRef); err != nil {
			return outcome{}, err
		}
		if err := db.trackImage(ctx, next.ID, image.PreviousRef); err != nil {
			return outcome{}, err
		}
	}
	head, err := runCommand(ctx, time.Minute, out, workspace, "", true, "git",
		"ls-remote", "--exit-code", "origin", mainRef)
	if err != nil {
		return outcome{}, err
	}
	if head != next.SHA+"\t"+mainRef {
		return outcome{status: "skipped", detail: "main has advanced since this delivery"}, nil
	}
	if err := db.savePlan(ctx, next.ID, plan); err != nil {
		return outcome{}, err
	}
	next.Stage = "deploy"
	return completeDeployment(ctx, db, *next, plan, out, false), nil
}
func pathInWorkspace(workspace, path string) (string, error) {
	root, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, path))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(relative) {
		return "", errors.New("path resolves outside the checkout")
	}
	return resolved, nil
}

func runCommand(ctx context.Context, timeout time.Duration, log io.Writer, dir, image string,
	capture bool, name string, args ...string) (string, error) {
	var env []string
	if image != "" {
		env = []string{"DEPLOY_IMAGE=" + image}
	}
	return runWithEnv(ctx, timeout, log, dir, env, capture, name, args...)
}

func runWithEnv(ctx context.Context, timeout time.Duration, log io.Writer, dir string, env []string,
	capture bool, name string, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, name, args...)
	cmd.Dir, cmd.Stderr, cmd.WaitDelay = dir, log, 2*time.Second
	for _, entry := range cmd.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		key = strings.ToUpper(key)
		switch key {
		case "JOB4J_WEBHOOK_SECRET", "JOB4J_TELEGRAM_TOKEN", "JOB4J_ADMIN_TOKEN", "JOB4J_POSTGRES_DSN", "GIT_TERMINAL_PROMPT":
			continue
		}
		if imageEnvName.MatchString(key) {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, env...)
	var stdout strings.Builder
	cmd.Stdout = log
	if capture {
		cmd.Stdout = &stdout
	}
	if err := cmd.Run(); err != nil {
		if cmdCtx.Err() != nil {
			err = cmdCtx.Err()
		}
		return "", fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func waitReady(ctx context.Context, healthURL string) error {
	client := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			return err
		}
		response, err := client.Do(req)
		if err == nil {
			response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("application health check: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
