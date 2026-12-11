package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	args := os.Args[1:]
	check := len(args) > 0 && args[0] == "--check-config"
	if check {
		args = args[1:]
	}
	if len(args) > 1 {
		log.Fatal("usage: job4j-deploy [--check-config] [.env]")
	}
	filename := ".env"
	if len(args) == 1 {
		filename = args[0]
	}
	cfg, err := loadConfig(filename)
	if err != nil {
		log.Fatal(err)
	}
	if check {
		ready, _ := cfg.readyURL()
		fmt.Println(ready)
		fmt.Println(cfg.UIDir)
		return
	}
	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func run(cfg serverConfig) error {
	for _, dir := range []string{cfg.DataDir, filepath.Join(cfg.DataDir, "logs")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	db, err := openStore(cfg.PostgresDSN)
	if err != nil {
		return err
	}
	defer db.Close()
	startup, cancelStartup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStartup()
	unlock, err := db.lockWorker(startup)
	if err != nil {
		return err
	}
	defer unlock()
	if err := db.migrate(startup); err != nil {
		return err
	}
	cancelStartup()

	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mux := http.NewServeMux()
	if cfg.WebhookSecret != "" {
		mux.HandleFunc("POST /webhooks/github/{owner}/{repository}", webhook(db, []byte(cfg.WebhookSecret)))
	}
	registerPanel(mux, db, cfg, cfg.AdminToken, []byte(cfg.WebhookSecret))
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 9 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		work(ctx, db, cfg)
	}()
	notifierDone := make(chan struct{})
	go func() {
		defer close(notifierDone)
		if cfg.TelegramToken != "" {
			notify(ctx, db, &http.Client{Timeout: 10 * time.Second}, "https://api.telegram.org/bot"+cfg.TelegramToken+"/sendMessage")
		}
	}()
	log.Printf("listening on %s", listener.Addr())

	select {
	case <-ctx.Done():
	case err = <-serveErr:
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(shutdown)
	<-workerDone
	<-notifierDone
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return shutdownErr
}
