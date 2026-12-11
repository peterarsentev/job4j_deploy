package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"time"
)

type store struct{ *sql.DB }

var errPlanMissing = sql.ErrNoRows

type job struct {
	ID        int64
	SHA       string
	ProjectID int64
	Stage     string
}

func (s *store) accept(ctx context.Context, deliveryID, sha string, projectID int64) (bool, error) {
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO deliveries (id) VALUES ($1) ON CONFLICT(id) DO NOTHING`, deliveryID)
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if inserted == 1 && sha != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (delivery_id, sha, project_id) VALUES ($1, $2, $3)`, deliveryID, sha, projectID); err != nil {
			return false, err
		}
	}
	return inserted == 1 && sha != "", tx.Commit()
}

func (s *store) claim(ctx context.Context) (job, bool, error) {
	var next job
	err := s.QueryRowContext(ctx, `
		UPDATE jobs SET status = 'running', stage = 'checkout', started_at = CURRENT_TIMESTAMP
		WHERE id = (SELECT id FROM jobs WHERE status = 'queued' ORDER BY id LIMIT 1)
		RETURNING id, sha, stage, project_id`).Scan(&next.ID, &next.SHA, &next.Stage, &next.ProjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return job{}, false, nil
	}
	return next, err == nil, err
}

func (s *store) stage(ctx context.Context, id int64, stage string) error {
	_, err := s.ExecContext(ctx, "UPDATE jobs SET stage = $1 WHERE id = $2", stage, id)
	return err
}

func (s *store) interrupted(ctx context.Context) (job, bool, error) {
	var next job
	err := s.QueryRowContext(ctx, "SELECT id, sha, stage, project_id FROM jobs WHERE status = 'running' ORDER BY id LIMIT 1").
		Scan(&next.ID, &next.SHA, &next.Stage, &next.ProjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return job{}, false, nil
	}
	return next, err == nil, err
}

func (s *store) requeue(ctx context.Context, id int64) error {
	_, err := s.ExecContext(ctx, "UPDATE jobs SET status = 'queued', stage = 'queued' WHERE id = $1", id)
	return err
}

func (s *store) savePlan(ctx context.Context, id int64, plan deployment) error {
	raw, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO deployments (job_id, plan) VALUES ($1, $2)", id, raw); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET stage = 'deploy', image_id = $1 WHERE id = $2", plan.Images[0].NewID, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) plan(ctx context.Context, id int64) (deployment, error) {
	var raw []byte
	var plan deployment
	err := s.QueryRowContext(ctx, "SELECT plan FROM deployments WHERE job_id = $1", id).Scan(&raw)
	if err != nil {
		return plan, err
	}
	return plan, json.Unmarshal(raw, &plan)
}

func (s *store) trackImage(ctx context.Context, id int64, ref string) error {
	_, err := s.ExecContext(ctx, `
		INSERT INTO image_refs(ref, job_id) VALUES ($1, $2) ON CONFLICT(ref) DO UPDATE SET job_id = excluded.job_id`, ref, id)
	return err
}

func (s *store) finish(next job, cfg config, result outcome) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stage string
	var elapsed int64
	detail := result.detail
	if result.rollback != "" {
		detail += "; rollback: " + result.rollback
	}
	err = tx.QueryRowContext(ctx, `
		UPDATE jobs SET status = $1, detail = $2, finished_at = CURRENT_TIMESTAMP WHERE id = $3
		RETURNING stage, coalesce(extract(epoch from (CURRENT_TIMESTAMP - started_at))::bigint, 0)`, result.status, detail, next.ID).Scan(&stage, &elapsed)
	if err != nil {
		return err
	}
	if result.failureStage != "" {
		stage = result.failureStage
	}
	if cfg.TelegramChat != "" && result.status != "skipped" {
		body := notificationText(cfg, next, result, stage, time.Duration(elapsed)*time.Second)
		if _, err := tx.ExecContext(ctx, "INSERT INTO notifications(job_id, chat, body) VALUES($1, $2, $3)", next.ID, cfg.TelegramChat, body); err != nil {
			return err
		}
	}
	return tx.Commit()
}
