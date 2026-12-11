package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"
)

func releaseManually(ctx context.Context, db *store, cfg config, next *job, out io.Writer) (outcome, error) {
	root := filepath.Join(cfg.DataDir, "checkouts")
	if err := os.MkdirAll(root, 0700); err != nil {
		return outcome{}, err
	}
	workspace, err := os.MkdirTemp(root, fmt.Sprintf("job-%d-", next.ID))
	if err != nil {
		return outcome{}, err
	}
	keep := false
	defer func() {
		if !keep {
			if err := os.RemoveAll(workspace); err != nil {
				log.Printf("clean manual job %d checkout: %v", next.ID, err)
			}
		}
	}()

	remote := cfg.RepositorySSH
	if cfg.GitURL != "" {
		remote = cfg.GitURL
	}
	fmt.Fprintln(out, "Cloning main")
	if _, err := runCommand(ctx, 3*time.Minute, out, workspace, "", false, "git",
		"clone", "--no-local", "--single-branch", "--branch", "main", "--", remote, "."); err != nil {
		return outcome{}, err
	}
	next.SHA, err = runCommand(ctx, time.Minute, out, workspace, "", true, "git", "rev-parse", "HEAD")
	if err != nil {
		return outcome{}, err
	}
	if !commitSHA.MatchString(next.SHA) {
		return outcome{}, errors.New("Git returned an invalid commit SHA")
	}
	if err := db.revision(ctx, next.ID, next.SHA); err != nil {
		return outcome{}, err
	}
	fmt.Fprintf(out, "Commit %s\n", next.SHA)
	if _, err := pathInWorkspace(workspace, "compose.yaml"); err != nil {
		return outcome{}, fmt.Errorf("compose.yaml in the repository root: %w", err)
	}
	plan := deployment{
		Manual: true, ComposeFile: filepath.Join(workspace, "compose.yaml"), ComposeProject: cfg.ComposeProject,
	}
	if err := db.stage(ctx, next.ID, "build"); err != nil {
		return outcome{}, err
	}
	build := []string{"build"}
	if cfg.BuildBuilder != "" {
		build = append(build, "--builder", cfg.BuildBuilder)
	}
	fmt.Fprintln(out, "Building Compose services")
	if err := plan.manualCommand(ctx, cfg.buildTimeout(), out, build...); err != nil {
		return outcome{}, err
	}
	// Keep the checkout once activation is possible. Compose may bind-mount files from it.
	keep = true
	if err := db.savePlan(ctx, next.ID, plan); err != nil {
		return outcome{}, err
	}
	return activateManual(ctx, plan, out), nil
}

func (d deployment) manualCommand(ctx context.Context, timeout time.Duration, out io.Writer, args ...string) error {
	prefix := []string{
		"compose", "--ansi", "never", "--progress", "plain",
		"--project-name", d.ComposeProject, "--file", d.ComposeFile,
	}
	_, err := runCommand(ctx, timeout, out, filepath.Dir(d.ComposeFile), "", false, "docker", append(prefix, args...)...)
	return err
}

func activateManual(ctx context.Context, plan deployment, out io.Writer) outcome {
	fmt.Fprintln(out, "Starting Compose services")
	err := plan.manualCommand(ctx, 2*time.Minute, out, "up", "--detach", "--no-build", "--wait", "--wait-timeout", "60")
	if ctx.Err() == nil {
		fmt.Fprintln(out, "Recent container logs")
		if logErr := plan.manualCommand(ctx, 8*time.Second, out, "logs", "--no-color", "--tail", "60"); logErr != nil {
			fmt.Fprintln(out, "Read container logs:", logErr)
		}
	}
	if err != nil {
		return outcome{status: "failed", detail: err.Error(), failureStage: "deploy"}
	}
	return outcome{status: "succeeded"}
}
