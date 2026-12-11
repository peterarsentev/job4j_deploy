package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
)

const mainRef = "refs/heads/main"

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func projectSecret(root []byte, repository string) string {
	mac := hmac.New(sha256.New, root)
	mac.Write([]byte("job4j-deploy/webhook/" + strings.ToLower(repository)))
	return hex.EncodeToString(mac.Sum(nil))
}

func webhook(db *store, root []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repository := strings.ToLower(r.PathValue("owner") + "/" + r.PathValue("repository"))
		if !githubRepoName.MatchString(repository) {
			http.NotFound(w, r)
			return
		}
		const maxBody = 25 * 1024 * 1024
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "cannot read payload", http.StatusBadRequest)
			return
		}
		if !validSignature([]byte(projectSecret(root, repository)), body, r.Header.Get("X-Hub-Signature-256")) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		projectID, err := db.repository(r.Context(), repository)
		if errors.Is(err, sql.ErrNoRows) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil {
			log.Printf("load webhook project: %v", err)
			http.Error(w, "cannot load project", http.StatusServiceUnavailable)
			return
		}
		delivery := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
		if delivery == "" || len(delivery) > 128 {
			http.Error(w, "invalid delivery ID", http.StatusBadRequest)
			return
		}
		var sha string
		if r.Header.Get("X-GitHub-Event") == "push" {
			var push struct {
				Ref        string `json:"ref"`
				After      string `json:"after"`
				Deleted    bool   `json:"deleted"`
				Repository struct {
					FullName string `json:"full_name"`
				} `json:"repository"`
			}
			if err := json.Unmarshal(body, &push); err != nil || push.Ref == "" || push.Repository.FullName == "" {
				http.Error(w, "invalid push payload", http.StatusBadRequest)
				return
			}
			if strings.EqualFold(push.Repository.FullName, repository) && push.Ref == mainRef && !push.Deleted {
				if !commitSHA.MatchString(push.After) || strings.Trim(push.After, "0") == "" {
					http.Error(w, "invalid commit SHA", http.StatusBadRequest)
					return
				}
				sha = push.After
			}
		}
		queued, err := db.accept(r.Context(), delivery, sha, projectID)
		if err != nil {
			log.Printf("store delivery: %v", err)
			http.Error(w, "cannot store delivery", http.StatusServiceUnavailable)
			return
		}
		if queued {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func validSignature(secret, body []byte, header string) bool {
	signature, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(signature) != sha256.Size*2 {
		return false
	}
	actual, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(actual, mac.Sum(nil))
}
