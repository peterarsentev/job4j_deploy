package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type serverConfig struct {
	Listen        string
	DataDir       string
	ComposeDir    string
	UIDir         string
	PublicURL     string
	PostgresDSN   string
	AdminToken    string
	WebhookSecret string
	BuildBuilder  string
	TelegramChat  string
	TelegramToken string
}

type config struct {
	ID             int64    `json:"id,omitempty"`
	Name           string   `json:"name,omitempty"`
	RepositorySSH  string   `json:"repository_ssh,omitempty"`
	Enabled        bool     `json:"enabled"`
	GitHubRepo     string   `json:"github_repository"`
	SSH            bool     `json:"ssh"`
	ComposeFile    string   `json:"compose_file"`
	ComposeProject string   `json:"compose_project"`
	Targets        []target `json:"targets"`
	RollbackSafe   bool     `json:"rollback_safe"`
	BuildSeconds   int      `json:"build_seconds"`
	ReadySeconds   int      `json:"ready_seconds"`

	DataDir      string `json:"-"`
	GitURL       string `json:"git_url_internal,omitempty"`
	BuildBuilder string `json:"-"`
	TelegramChat string `json:"-"`
}

type target struct {
	Dockerfile   string `json:"dockerfile"`
	BuildContext string `json:"build_context"`
	BuildTarget  string `json:"build_target"`
	Image        string `json:"image"`
	ImageEnv     string `json:"image_env"`
	Service      string `json:"compose_service"`
	HealthURL    string `json:"health_url"`
}

var composeProjectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
var imageEnvName = regexp.MustCompile(`^DEPLOY_IMAGE(?:_[A-Z][A-Z0-9_]*)?$`)
var githubRepoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (cfg config) buildTimeout() time.Duration {
	if cfg.BuildSeconds == 0 {
		return 30 * time.Minute
	}
	return time.Duration(cfg.BuildSeconds) * time.Second
}

func (cfg config) readyTimeout() time.Duration {
	if cfg.ReadySeconds == 0 {
		return time.Minute
	}
	return time.Duration(cfg.ReadySeconds) * time.Second
}

func loadConfig(filename string) (serverConfig, error) {
	values, err := readEnvFile(filename)
	if err != nil {
		return serverConfig{}, err
	}
	get := func(key, fallback string) string {
		if value, ok := os.LookupEnv(key); ok {
			return value
		}
		if value, ok := values[key]; ok {
			return value
		}
		return fallback
	}
	cfg := serverConfig{
		Listen:        get("JOB4J_LISTEN", "127.0.0.1:18080"),
		DataDir:       get("JOB4J_DATA_DIR", ".local"),
		ComposeDir:    get("JOB4J_COMPOSE_DIR", "examples"),
		UIDir:         get("JOB4J_UI_DIR", "web/dist"),
		PublicURL:     get("JOB4J_PUBLIC_URL", ""),
		PostgresDSN:   get("JOB4J_POSTGRES_DSN", ""),
		AdminToken:    get("JOB4J_ADMIN_TOKEN", ""),
		WebhookSecret: get("JOB4J_WEBHOOK_SECRET", ""),
		BuildBuilder:  get("JOB4J_BUILD_BUILDER", ""),
		TelegramChat:  get("JOB4J_TELEGRAM_CHAT", ""),
		TelegramToken: get("JOB4J_TELEGRAM_TOKEN", ""),
	}
	if cfg.PostgresDSN == "" {
		return cfg, errors.New("JOB4J_POSTGRES_DSN is required")
	}
	if len(cfg.AdminToken) < 24 {
		return cfg, errors.New("JOB4J_ADMIN_TOKEN must contain at least 24 characters")
	}
	if (cfg.TelegramToken == "") != (cfg.TelegramChat == "") {
		return cfg, errors.New("JOB4J_TELEGRAM_CHAT and JOB4J_TELEGRAM_TOKEN must be configured together")
	}
	if _, err := cfg.readyURL(); err != nil {
		return cfg, err
	}
	if cfg.PublicURL != "" {
		address, err := url.Parse(cfg.PublicURL)
		if err != nil || address.Scheme != "https" || address.Host == "" || address.User != nil ||
			address.RawQuery != "" || address.ForceQuery || address.Fragment != "" {
			return cfg, errors.New("JOB4J_PUBLIC_URL must be an HTTPS URL without credentials, query or fragment")
		}
		prefix := strings.TrimSuffix(address.Path, "/")
		if prefix != "" && (prefix != path.Clean(prefix) || address.EscapedPath() != address.Path) {
			return cfg, errors.New("JOB4J_PUBLIC_URL must use a clean path prefix")
		}
		address.Path = prefix
		cfg.PublicURL = address.String()
	}
	base, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return cfg, err
	}
	for _, field := range []*string{&cfg.DataDir, &cfg.ComposeDir, &cfg.UIDir} {
		if *field == "" || strings.ContainsAny(*field, "\r\n") {
			return cfg, errors.New("JOB4J_DATA_DIR, JOB4J_COMPOSE_DIR and JOB4J_UI_DIR must be nonempty paths")
		}
		if !filepath.IsAbs(*field) {
			*field = filepath.Join(base, *field)
		}
	}
	return cfg, nil
}

func readEnvFile(filename string) (map[string]string, error) {
	values := make(map[string]string)
	file, err := os.Open(filename)
	if errors.Is(err, os.ErrNotExist) {
		return values, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\uFEFF"))
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		name, value, found := strings.Cut(strings.TrimPrefix(text, "export "), "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !found || !envName.MatchString(name) {
			return nil, fmt.Errorf("%s:%d: expected NAME=value", filename, line)
		}
		if strings.HasPrefix(value, "'") || strings.HasPrefix(value, `"`) {
			if len(value) < 2 || value[len(value)-1] != value[0] {
				return nil, fmt.Errorf("%s:%d: unclosed quote", filename, line)
			}
			value = value[1 : len(value)-1]
		}
		values[name] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", filename, err)
	}
	return values, nil
}

func (cfg serverConfig) readyURL() (string, error) {
	host, port, err := net.SplitHostPort(cfg.Listen)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || number < 1 || number > 65535 {
		return "", errors.New("JOB4J_LISTEN must be a host with a fixed numeric port")
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, port), Path: "/readyz"}).String(), nil
}
func (cfg *config) validate() error {
	cfg.GitHubRepo = strings.ToLower(strings.TrimSpace(cfg.GitHubRepo))
	if !githubRepoName.MatchString(cfg.GitHubRepo) || strings.Contains(cfg.GitHubRepo, "/.") || strings.HasPrefix(cfg.GitHubRepo, ".") {
		return errors.New("github_repository must be owner/name")
	}
	if !composeProjectName.MatchString(cfg.ComposeProject) || !filepath.IsLocal(cfg.ComposeFile) {
		return errors.New("compose_project and a relative compose_file are required")
	}
	if cfg.BuildSeconds < 0 || cfg.BuildSeconds > 86400 || cfg.ReadySeconds < 0 || cfg.ReadySeconds > 3600 {
		return errors.New("build_seconds or ready_seconds is out of range")
	}
	if len(cfg.Targets) == 0 || len(cfg.Targets) > 10 {
		return errors.New("provide 1–10 targets")
	}
	services, images, variables := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := range cfg.Targets {
		t := &cfg.Targets[i]
		if t.Dockerfile == "" {
			t.Dockerfile = "Dockerfile"
		}
		if t.BuildContext == "" {
			t.BuildContext = "."
		}
		if t.ImageEnv == "" && len(cfg.Targets) == 1 {
			t.ImageEnv = "DEPLOY_IMAGE"
		}
		if !filepath.IsLocal(t.Dockerfile) || !filepath.IsLocal(t.BuildContext) {
			return errors.New("dockerfile and build_context must be relative to the repository root")
		}
		if t.Image == "" || strings.HasPrefix(t.Image, "-") || strings.ContainsAny(t.Image, "@ \t\r\n") ||
			strings.Contains(filepath.Base(t.Image), ":") || !composeProjectName.MatchString(t.Service) ||
			!imageEnvName.MatchString(t.ImageEnv) {
			return errors.New("target requires an untagged image name, compose_service and valid image_env")
		}
		if services[t.Service] || images[t.Image] || variables[t.ImageEnv] {
			return errors.New("each target requires a unique compose_service, image and image_env")
		}
		services[t.Service], images[t.Image], variables[t.ImageEnv] = true, true, true
		health, err := url.Parse(t.HealthURL)
		if err != nil || health.Host == "" || (health.Scheme != "http" && health.Scheme != "https") {
			return errors.New("target health_url must be an HTTP(S) URL")
		}
	}
	return nil
}

func (host serverConfig) runtime(cfg config) config {
	cfg.DataDir, cfg.BuildBuilder, cfg.TelegramChat = host.DataDir, host.BuildBuilder, host.TelegramChat
	return cfg
}

func (host serverConfig) prepare(cfg config) (config, error) {
	if cfg.GitURL == "" {
		cfg.GitURL = "https://github.com/" + cfg.GitHubRepo + ".git"
		if cfg.SSH {
			cfg.GitURL = "git@github.com:" + cfg.GitHubRepo + ".git"
		}
	}
	compose, err := pathInWorkspace(host.ComposeDir, cfg.ComposeFile)
	if err != nil {
		return cfg, fmt.Errorf("compose_file: %w", err)
	}
	info, err := os.Stat(compose)
	if err != nil {
		return cfg, err
	}
	if !info.Mode().IsRegular() {
		return cfg, errors.New("compose_file must be a regular file")
	}
	cfg.ComposeFile = compose
	return cfg, nil
}
