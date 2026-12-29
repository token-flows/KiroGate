package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kiroacp/internal/accounts"
	"kiroacp/internal/acp"
	"kiroacp/internal/api"
)

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func main() {
	key := strings.TrimSpace(os.Getenv("PROXY_API_KEY"))
	if key == "" || strings.ContainsAny(key, " \t\n\r") {
		log.Fatal("set PROXY_API_KEY to a non-empty bearer token without whitespace")
	}
	adminKey := strings.TrimSpace(os.Getenv("ADMIN_API_KEY"))
	if adminKey == key || strings.ContainsAny(adminKey, " \t\n\r") {
		log.Fatal("ADMIN_API_KEY must be separate from PROXY_API_KEY and contain no whitespace")
	}
	// Do not pass HTTP bearer keys to the CLI or its children.
	for _, name := range []string{"PROXY_API_KEY", "ADMIN_API_KEY"} {
		if err := os.Unsetenv(name); err != nil {
			log.Fatal(err)
		}
	}
	binary, err := exec.LookPath(env("KIRO_CLI_PATH", "kiro-cli"))
	if err != nil {
		log.Fatal(err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		log.Fatal(err)
	}
	timeout, err := time.ParseDuration(env("REQUEST_TIMEOUT", "5m"))
	if err != nil || timeout <= 0 {
		log.Fatal("REQUEST_TIMEOUT must be a positive duration, e.g. 5m")
	}
	limit, err := strconv.Atoi(env("MAX_CONCURRENCY", "4"))
	if err != nil || limit < 1 {
		log.Fatal("MAX_CONCURRENCY must be a positive integer")
	}

	idleLimit, err := strconv.Atoi(env("ACP_MAX_IDLE", "4"))
	if err != nil || idleLimit < 0 || idleLimit > 128 {
		log.Fatal("ACP_MAX_IDLE must be 0-128")
	}
	idleTimeout, err := time.ParseDuration(env("ACP_IDLE_TIMEOUT", "5m"))
	if err != nil || idleTimeout <= 0 || idleTimeout > time.Hour {
		log.Fatal("ACP_IDLE_TIMEOUT must be a positive duration up to 1h")
	}
	reportEstimates, err := strconv.ParseBool(env("REPORT_ESTIMATED_USAGE", "false"))
	if err != nil {
		log.Fatal("REPORT_ESTIMATED_USAGE must be true or false")
	}
	pool := acp.NewPool(idleLimit, idleTimeout)
	defer pool.Close()
	client := acp.Client{Binary: binary, Pool: pool}
	var stateDir string
	if adminKey != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatal(err)
		}
		stateDir = filepath.Join(home, ".kiroacp")
		client.Accounts, err = accounts.Open(filepath.Join(stateDir, "accounts.json"))
		if err != nil {
			log.Fatal(err)
		}
	}
	mux := api.New(client, key, timeout, limit)
	mux.ReportEstimates.Store(reportEstimates)
	if client.Accounts != nil {
		if err := api.RegisterAdmin(mux, adminKey, client.Accounts, filepath.Join(stateDir, "concurrency.json")); err != nil {
			log.Fatal(err)
		}
		if err := mux.EnableSessionStore(filepath.Join(stateDir, "sessions.json")); err != nil {
			log.Printf("%v; using in-memory session mappings", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Addr:              env("LISTEN_ADDR", "127.0.0.1:8080"),
		Handler:           mux,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			log.Printf("shutdown: %v", err)
			_ = srv.Close()
		}
		close(done)
	}()
	log.Printf("Kiro ACP proxy listening on %s (limit=%d, timeout=%s)", srv.Addr, mux.MaxConcurrency(), timeout)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}
