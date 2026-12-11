package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

var errImageInUse = errors.New("image is assigned to another project")

func scanProject(row interface{ Scan(...any) error }) (config, error) {
	var cfg config
	var id int64
	var enabled bool
	var raw []byte
	if err := row.Scan(&id, &enabled, &raw); err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, err
	}
	cfg.ID, cfg.Enabled = id, enabled
	return cfg, nil
}

func (s *store) projects(ctx context.Context) ([]config, error) {
	rows, err := s.QueryContext(ctx, "SELECT id, enabled, settings FROM projects ORDER BY github_repository")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	configs := []config{}
	for rows.Next() {
		cfg, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		configs = append(configs, cfg)
	}
	return configs, rows.Err()
}

func (s *store) project(ctx context.Context, id int64) (config, error) {
	return scanProject(s.QueryRowContext(ctx, "SELECT id, enabled, settings FROM projects WHERE id = $1", id))
}

func (s *store) repository(ctx context.Context, name string) (int64, error) {
	var id int64
	err := s.QueryRowContext(ctx, "SELECT id FROM projects WHERE github_repository = $1 AND enabled", strings.ToLower(name)).Scan(&id)
	return id, err
}

func (s *store) saveProject(ctx context.Context, cfg config) (config, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return cfg, err
	}
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return cfg, err
	}
	defer tx.Rollback()
	if cfg.ID == 0 {
		err = tx.QueryRowContext(ctx, `
			INSERT INTO projects(github_repository, compose_project, settings, enabled)
			VALUES($1, $2, $3, $4) RETURNING id`, cfg.GitHubRepo, cfg.ComposeProject, raw, cfg.Enabled).Scan(&cfg.ID)
	} else {
		var updated int64
		err = tx.QueryRowContext(ctx, `
			UPDATE projects SET settings = $4, enabled = $5
			WHERE id = $1 AND github_repository = $2 AND compose_project = $3 RETURNING id`,
			cfg.ID, cfg.GitHubRepo, cfg.ComposeProject, raw, cfg.Enabled).Scan(&updated)
	}
	if err != nil {
		return cfg, err
	}
	for _, target := range cfg.Targets {
		var assigned int64
		err := tx.QueryRowContext(ctx, `
			INSERT INTO project_images(image, project_id) VALUES($1, $2)
			ON CONFLICT(image) DO UPDATE SET image = excluded.image
			WHERE project_images.project_id = excluded.project_id
			RETURNING project_id`, target.Image, cfg.ID).Scan(&assigned)
		if errors.Is(err, sql.ErrNoRows) {
			return cfg, errImageInUse
		}
		if err != nil {
			return cfg, err
		}
	}
	return cfg, tx.Commit()
}
