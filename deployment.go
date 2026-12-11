package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

type deployment struct {
	ComposeFile, ComposeProject string
	Manual                      bool
	RollbackSafe                bool
	ReadyTimeout                time.Duration
	Images                      []releaseImage
}

type releaseImage struct {
	Service, ImageEnv, HealthURL string
	NewRef, NewID                string
	PreviousRef, PreviousID      string
}

func (d deployment) compose(ctx context.Context, out io.Writer, previous, capture bool, args ...string) (string, error) {
	env := make([]string, 0, len(d.Images))
	for _, image := range d.Images {
		ref := image.NewRef
		if previous {
			ref = image.PreviousRef
		}
		env = append(env, image.ImageEnv+"="+ref)
	}
	return runWithEnv(ctx, 2*time.Minute, out, filepath.Dir(d.ComposeFile), env, capture, "docker",
		append([]string{"compose", "--project-name", d.ComposeProject, "--file", d.ComposeFile}, args...)...)
}

func (d deployment) validate(ctx context.Context, out io.Writer, previous bool) error {
	rendered, err := d.compose(ctx, out, previous, true, "config", "--format", "json")
	if err != nil {
		return err
	}
	var model struct {
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	}
	if err := json.Unmarshal([]byte(rendered), &model); err != nil {
		return fmt.Errorf("parse Compose config: %w", err)
	}
	for _, image := range d.Images {
		ref, expected := image.NewRef, image.NewID
		if previous {
			ref, expected = image.PreviousRef, image.PreviousID
		}
		if ref == "" || model.Services[image.Service].Image != ref {
			return fmt.Errorf("Compose service %s must use the image provided in %s", image.Service, image.ImageEnv)
		}
		actual, err := runCommand(ctx, time.Minute, out, filepath.Dir(d.ComposeFile), "", true, "docker",
			"image", "inspect", "--format", "{{.Id}}", ref)
		if err != nil {
			return err
		}
		if expected == "" || actual != expected {
			return fmt.Errorf("image tag for %s no longer points to the recorded image", image.Service)
		}
	}
	return nil
}

func (d deployment) start(ctx context.Context, out io.Writer, previous bool) error {
	args := []string{"up", "--detach", "--no-deps", "--no-build", "--pull", "never"}
	for _, image := range d.Images {
		args = append(args, image.Service)
	}
	_, err := d.compose(ctx, out, previous, false, args...)
	return err
}

func (d deployment) runningImage(ctx context.Context, out io.Writer, service string) (string, error) {
	container, err := d.compose(ctx, out, false, true, "ps", "--all", "--quiet", service)
	if err != nil || container == "" {
		return "", err
	}
	if strings.ContainsAny(container, "\r\n") {
		return "", fmt.Errorf("expected a single container for %s", service)
	}
	result, err := runCommand(ctx, time.Minute, out, filepath.Dir(d.ComposeFile), "", true, "docker", "inspect",
		"--format", "{{if .State.Running}}{{.Image}}{{end}}", container)
	return result, err
}

func (d deployment) match(ctx context.Context, out io.Writer, previous bool) (bool, error) {
	for _, image := range d.Images {
		expected := image.NewID
		if previous {
			expected = image.PreviousID
		}
		actual, err := d.runningImage(ctx, out, image.Service)
		if err != nil || actual != expected {
			return false, err
		}
	}
	return true, nil
}

func (d deployment) ready(ctx context.Context, out io.Writer, previous bool) error {
	for _, image := range d.Images {
		expected := image.NewID
		if previous {
			expected = image.PreviousID
		}
		actual, err := d.runningImage(ctx, out, image.Service)
		if err != nil {
			return err
		}
		if expected == "" || expected != actual {
			return fmt.Errorf("%s is not running the expected image", image.Service)
		}
		healthCtx, cancel := context.WithTimeout(ctx, d.ReadyTimeout)
		err = waitReady(healthCtx, image.HealthURL)
		cancel()
		if err != nil {
			return fmt.Errorf("%s: %w", image.Service, err)
		}
	}
	matches, err := d.match(ctx, out, previous)
	if err != nil {
		return err
	}
	if !matches {
		return errors.New("running images changed during readiness checks")
	}
	return nil
}

func completeDeployment(ctx context.Context, db *store, next job, plan deployment, out io.Writer, recovering bool) outcome {
	result := outcome{status: "failed", failureStage: next.Stage}
	var releaseErr error
	if recovering {
		fmt.Fprintln(out, "Reconciling an interrupted deployment")
		releaseErr = errors.New("deployment was interrupted")
		if next.Stage != "rollback" {
			matches, err := plan.match(ctx, out, false)
			if err != nil {
				releaseErr = err
			}
			if matches {
				releaseErr = plan.ready(ctx, out, false)
			}
		}
	} else {
		releaseErr = plan.start(ctx, out, false)
		if releaseErr == nil {
			releaseErr = db.stage(ctx, next.ID, "healthcheck")
			result.failureStage = "healthcheck"
		}
		if releaseErr == nil {
			releaseErr = plan.ready(ctx, out, false)
		}
	}
	if releaseErr == nil {
		return outcome{status: "succeeded"}
	}
	result.detail = releaseErr.Error()
	if ctx.Err() != nil {
		return result
	}
	fmt.Fprintf(out, "Deployment failed: %s\n", result.detail)
	args := []string{"logs", "--no-color", "--tail", "100"}
	for _, image := range plan.Images {
		args = append(args, image.Service)
	}
	logCtx, stopLogs := context.WithTimeout(ctx, 10*time.Second)
	_, logErr := plan.compose(logCtx, out, false, false, args...)
	stopLogs()
	if logErr != nil {
		fmt.Fprintf(out, "Read container logs: %s\n", logErr)
	}
	if err := plan.ready(ctx, out, true); err == nil {
		result.rollback = "previous images are healthy"
		return result
	}
	if !plan.RollbackSafe {
		result.rollback = "manual intervention required: rollback compatibility not configured"
		return result
	}
	for _, image := range plan.Images {
		if image.PreviousID == "" {
			result.rollback = "manual intervention required: previous image missing for " + image.Service
			return result
		}
	}
	if err := db.stage(ctx, next.ID, "rollback"); err != nil {
		result.rollback = "manual intervention required: could not record rollback start"
		return result
	}
	restoreErr := plan.validate(ctx, out, true)
	if restoreErr == nil {
		restoreErr = plan.start(ctx, out, true)
	}
	if restoreErr == nil {
		restoreErr = plan.ready(ctx, out, true)
	}
	if restoreErr != nil {
		result.rollback = "manual intervention required: " + restoreErr.Error()
		return result
	}
	result.rollback = "previous images restored and healthy"
	return result
}
