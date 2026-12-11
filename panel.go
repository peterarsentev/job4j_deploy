package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func registerPanel(mux *http.ServeMux, db *store, host serverConfig, token string, secret []byte) {
	expected := sha256.Sum256([]byte(token))
	api := func(pattern string, handle http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			value, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			hash := sha256.Sum256([]byte(value))
			if subtle.ConstantTimeCompare(hash[:], expected[:]) != 1 {
				http.Error(w, "operator token required", http.StatusUnauthorized)
				return
			}
			handle(w, r)
		})
	}
	api("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		projects, err := db.projects(r.Context())
		if err != nil {
			panelError(w, "загрузить проекты", err)
			return
		}
		for i := range projects {
			projects[i].GitURL = ""
		}
		writeJSON(w, http.StatusOK, projects)
	})
	save := func(w http.ResponseWriter, r *http.Request) {
		var cfg config
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&cfg); err != nil || cfg.GitURL != "" || cfg.ID != 0 {
			http.Error(w, "invalid project settings", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			http.Error(w, "expected a single project", http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPut {
			var ok bool
			cfg.ID, ok = parseID(w, r)
			if !ok {
				return
			}
		}
		if cfg.RepositorySSH != "" || cfg.Name != "" {
			manual, err := manualProject(cfg.Name, cfg.RepositorySSH)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			manual.ID = cfg.ID
			cfg = manual
		} else {
			if err := cfg.validate(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if _, err := host.prepare(cfg); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		saved, err := db.saveProject(r.Context(), cfg)
		var pgError *pgconn.PgError
		switch {
		case errors.Is(err, sql.ErrNoRows):
			http.Error(w, "project missing or repository and Compose project were changed", http.StatusConflict)
		case errors.Is(err, errImageInUse), errors.As(err, &pgError) && pgError.Code == "23505":
			http.Error(w, "repository, Compose project or image is already registered", http.StatusConflict)
		case err != nil:
			panelError(w, "сохранить проект", err)
		default:
			writeJSON(w, http.StatusOK, saved)
		}
	}
	api("POST /api/projects", save)
	api("PUT /api/projects/{id}", save)
	api("POST /api/projects/{id}/run", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseID(w, r)
		if !ok {
			return
		}
		jobID, err := db.enqueue(r.Context(), id)
		if errors.Is(err, errProjectDisabled) {
			http.Error(w, "project is disabled", http.StatusConflict)
			return
		}
		if err != nil {
			panelError(w, "поставить запуск в очередь", err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]int64{"job_id": jobID})
	})
	api("GET /api/projects/{id}/webhook", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseID(w, r)
		if !ok {
			return
		}
		cfg, err := db.project(r.Context(), id)
		if err != nil {
			panelError(w, "загрузить настройки webhook", err)
			return
		}
		if len(secret) == 0 || cfg.RepositorySSH != "" {
			http.NotFound(w, r)
			return
		}
		path := "/webhooks/github/" + cfg.GitHubRepo
		var publicURL string
		if host.PublicURL != "" {
			publicURL = host.PublicURL + path
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"path": path, "url": publicURL, "secret": projectSecret(secret, cfg.GitHubRepo),
		})
	})
	api("GET /api/projects/{id}/jobs", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseID(w, r)
		if !ok {
			return
		}
		rows, err := db.QueryContext(r.Context(), `
			SELECT j.id, j.sha, j.stage, j.status, j.detail, j.created_at, coalesce(n.state, '')
			FROM jobs j LEFT JOIN notifications n ON n.job_id = j.id
			WHERE j.project_id = $1 ORDER BY j.id DESC LIMIT 50`, id)
		if err != nil {
			panelError(w, "загрузить историю запусков", err)
			return
		}
		defer rows.Close()
		type entry struct {
			ID           int64     `json:"id"`
			SHA          string    `json:"sha"`
			Stage        string    `json:"stage"`
			Status       string    `json:"status"`
			Detail       string    `json:"detail"`
			Created      time.Time `json:"created_at"`
			Notification string    `json:"notification"`
		}
		jobs := []entry{}
		for rows.Next() {
			var j entry
			if err := rows.Scan(&j.ID, &j.SHA, &j.Stage, &j.Status, &j.Detail, &j.Created, &j.Notification); err != nil {
				panelError(w, "прочитать запись о запуске", err)
				return
			}
			jobs = append(jobs, j)
		}
		if err := rows.Err(); err != nil {
			panelError(w, "прочитать историю запусков", err)
			return
		}
		writeJSON(w, http.StatusOK, jobs)
	})
	api("GET /api/jobs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseID(w, r)
		if !ok {
			return
		}
		file, err := os.Open(filepath.Join(host.DataDir, "logs", fmt.Sprintf("%d.log", id)))
		if errors.Is(err, os.ErrNotExist) {
			if r.URL.Query().Get("tail") == "1" {
				var pending bool
				err := db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM jobs WHERE id = $1 AND status IN ('queued', 'running'))", id).Scan(&pending)
				if err != nil {
					panelError(w, "проверить состояние запуска", err)
					return
				}
				if pending {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					return
				}
			}
			http.NotFound(w, r)
			return
		}
		if err != nil {
			panelError(w, "открыть файл лога запуска", err)
			return
		}
		defer file.Close()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.URL.Query().Get("tail") == "1" {
			info, err := file.Stat()
			if err == nil && info.Size() > panelLogLimit {
				file.Seek(-panelLogLimit, io.SeekEnd)
			}
			io.Copy(w, io.LimitReader(file, panelLogLimit))
			return
		}
		io.Copy(w, io.LimitReader(file, maxJobLog))
	})
	api("GET /api/projects/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseID(w, r)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		plan, err := db.latestManualPlan(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			panelError(w, "найти последний запуск Compose", err)
			return
		}
		var tail panelLogTail
		if err := plan.manualCommand(r.Context(), 5*time.Second, &tail, "logs", "--no-color", "--tail", "60"); err != nil {
			if r.Context().Err() != nil {
				return
			}
			log.Printf("read Compose logs for project %d: %v", id, err)
			detail := strings.TrimSpace(string(tail.data))
			if detail == "" {
				detail = err.Error()
			}
			http.Error(w, "Docker Compose не смог прочитать логи контейнеров.\n"+detail, http.StatusBadGateway)
			return
		}
		w.Write(tail.data)
	})
	for route, file := range map[string]string{"/{$}": "index.html", "/app.js": "app.js", "/app.css": "app.css"} {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFile(w, r, filepath.Join(host.UIDir, file))
		})
	}
}

const panelLogLimit = 128 << 10

type panelLogTail struct{ data []byte }

func (tail *panelLogTail) Write(p []byte) (int, error) {
	if len(p) >= panelLogLimit {
		tail.data = append(tail.data[:0], p[len(p)-panelLogLimit:]...)
	} else {
		if excess := len(tail.data) + len(p) - panelLogLimit; excess > 0 {
			tail.data = tail.data[:copy(tail.data, tail.data[excess:])]
		}
		tail.data = append(tail.data, p...)
	}
	return len(p), nil
}

func parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid ID", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func panelError(w http.ResponseWriter, operation string, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	log.Printf("panel: %s: %v", operation, err)
	message := "Не удалось " + operation + "."
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		if pgError.Code == "23502" && pgError.TableName == "jobs" && pgError.ColumnName == "delivery_id" {
			http.Error(w, message+" Схема PostgreSQL устарела: jobs.delivery_id требует значение, а ручной Run создаёт задание без webhook.", http.StatusConflict)
			return
		}
		message += " PostgreSQL SQLSTATE " + pgError.Code + "."
	}
	http.Error(w, message+" Подробности в .local/deploy.log на хосте.", http.StatusInternalServerError)
}
