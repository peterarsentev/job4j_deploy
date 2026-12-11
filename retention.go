package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxJobLog = 4 << 20
	keptLogs  = 50
)

type jobLog struct {
	*os.File
	remaining int64
}

func openJobLog(dataDir string, id int64) (*jobLog, error) {
	f, err := os.OpenFile(filepath.Join(dataDir, "logs", fmt.Sprintf("%d.log", id)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &jobLog{File: f, remaining: max(0, maxJobLog-info.Size())}, nil
}

func (l *jobLog) Write(p []byte) (int, error) {
	const marker = "\n[log limit reached]\n"
	if l.remaining == 0 {
		return len(p), nil
	}
	count := int64(len(p))
	if count >= l.remaining-int64(len(marker)) {
		count = max(0, l.remaining-int64(len(marker)))
		if _, err := l.File.Write(p[:count]); err != nil {
			return 0, err
		}
		if _, err := io.WriteString(l.File, marker); err != nil {
			return int(count), err
		}
		l.remaining = 0
		return len(p), nil
	}
	n, err := l.File.Write(p)
	l.remaining -= int64(n)
	return n, err
}

func pruneLogs(dataDir string, currentID int64) {
	dir := filepath.Join(dataDir, "logs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("list job logs: %v", err)
		return
	}
	var ids []int64
	for _, entry := range entries {
		base, ok := strings.CutSuffix(entry.Name(), ".log")
		id, err := strconv.ParseInt(base, 10, 64)
		if !entry.IsDir() && ok && err == nil && id > 0 && id != currentID && strconv.FormatInt(id, 10) == base {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids[:max(0, len(ids)-keptLogs+1)] {
		if err := os.Remove(filepath.Join(dir, fmt.Sprintf("%d.log", id))); err != nil {
			log.Printf("prune job log: %v", err)
		}
	}
}

func pruneImages(ctx context.Context, db *store, cfg config, projectID int64, out io.Writer) {
	if ctx.Err() != nil {
		return
	}
	// Keep refs from the latest rollout attempt, the last two successes, and
	// the ten most recent builds. Docker also protects refs used by containers.
	rows, err := db.QueryContext(ctx, `
		SELECT ref FROM image_refs r JOIN jobs j ON j.id = r.job_id
		WHERE j.project_id = $1 AND job_id NOT IN (SELECT id FROM jobs WHERE project_id = $1 ORDER BY id DESC LIMIT 10)
		AND job_id NOT IN (SELECT d.job_id FROM deployments d JOIN jobs p ON p.id = d.job_id WHERE p.project_id = $1 ORDER BY d.job_id DESC LIMIT 1)
		AND job_id NOT IN (SELECT id FROM jobs WHERE status = 'succeeded' AND project_id = $1 ORDER BY id DESC LIMIT 2)
		ORDER BY job_id DESC LIMIT 10`, projectID)
	if err != nil {
		log.Printf("list stale images: %v", err)
		return
	}
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			log.Printf("read stale image: %v", err)
			break
		}
		refs = append(refs, ref)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(refs) == 0 {
		return
	}
	listed, err := runCommand(ctx, time.Minute, out, cfg.DataDir, "", true, "docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return
	}
	exists := map[string]bool{}
	for _, ref := range strings.Fields(listed) {
		exists[ref] = true
	}
	containers, err := runCommand(ctx, time.Minute, out, cfg.DataDir, "", true, "docker", "container", "ls", "--all", "--quiet")
	if err != nil {
		return
	}
	inUse := map[string]bool{}
	if ids := strings.Fields(containers); len(ids) != 0 {
		refs, err := runCommand(ctx, time.Minute, out, cfg.DataDir, "", true, "docker",
			append([]string{"container", "inspect", "--format", "{{.Config.Image}}"}, ids...)...)
		if err != nil {
			return
		}
		for _, ref := range strings.Fields(refs) {
			inUse[ref] = true
		}
	}
	for _, ref := range refs {
		if inUse[ref] {
			continue
		}
		if exists[ref] {
			if _, err := runCommand(ctx, 10*time.Second, out, cfg.DataDir, "", false, "docker", "image", "rm", "--", ref); err != nil {
				continue
			}
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM image_refs WHERE ref = $1", ref); err != nil {
			log.Printf("forget stale image: %v", err)
		}
	}
}
