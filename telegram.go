package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

func notificationText(cfg config, next job, result outcome, stage string, elapsed time.Duration) string {
	var text strings.Builder
	fmt.Fprintf(&text, "%s — %s\nmain · %.12s · %s", cfg.ComposeProject, result.status, next.SHA, elapsed)
	if cfg.GitHubRepo != "" {
		fmt.Fprintf(&text, "\nhttps://github.com/%s/commit/%s", cfg.GitHubRepo, next.SHA)
	}
	if result.detail != "" {
		fmt.Fprintf(&text, "\n%s: %s", stage, result.detail)
	}
	if result.rollback != "" {
		fmt.Fprintf(&text, "\nRollback: %s", result.rollback)
	}
	runes := []rune(text.String())
	if len(runes) > 4000 {
		return string(runes[:3999]) + "…"
	}
	return text.String()
}

func notify(ctx context.Context, db *store, client *http.Client, endpoint string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := sendNextNotification(ctx, db, client, endpoint, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("process Telegram queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func sendNextNotification(ctx context.Context, db *store, client *http.Client, endpoint string, now time.Time) error {
	var jobID int64
	var chat, body string
	var attempts int
	err := db.QueryRowContext(ctx, `
		SELECT job_id, chat, body, attempts FROM notifications
		WHERE state = 'pending' AND next_at <= $1 ORDER BY next_at, job_id LIMIT 1`, now.Unix()).
		Scan(&jobID, &chat, &body, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	state, reason, retryAfter := sendTelegram(ctx, client, endpoint, chat, body)
	nextAt := int64(0)
	if state == "pending" {
		delay := max(time.Duration(1<<min(attempts, 8))*5*time.Second, retryAfter)
		nextAt = now.Add(delay).Unix()
	}
	// Record a Telegram response even if shutdown was requested during the send.
	if ctx.Err() != nil && state == "pending" {
		return ctx.Err()
	}
	saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = db.ExecContext(saveCtx, `
		UPDATE notifications SET attempts = attempts + 1, state = $1, last_error = $2, next_at = $3 WHERE job_id = $4`,
		state, reason, nextAt, jobID)
	return err
}

func sendTelegram(ctx context.Context, client *http.Client, endpoint, chat, text string) (state, reason string, delay time.Duration) {
	body, _ := json.Marshal(map[string]string{"chat_id": chat, "text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "failed", "invalid Telegram endpoint", 0
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return "pending", "Telegram connection failed", 0
	}
	defer res.Body.Close()
	var message struct {
		OK         bool `json:"ok"`
		ErrorCode  int  `json:"error_code"`
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(res.Body, 64*1024)).Decode(&message)
	if res.StatusCode >= 200 && res.StatusCode < 300 && decodeErr == nil && message.OK {
		return "sent", "", 0
	}
	code := message.ErrorCode
	if code == 0 {
		code = res.StatusCode
	}
	reason = fmt.Sprintf("Telegram response %d", code)
	if code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code >= 500 || code < 400 {
		return "pending", reason, time.Duration(min(message.Parameters.RetryAfter, 86400)) * time.Second
	}
	return "failed", reason, 0
}
