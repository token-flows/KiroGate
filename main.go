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
	// Do not pass the HTTP bearer key to the CLI or its children.
	if err := os.Unsetenv("PROXY_API_KEY"); err != nil {
		log.Fatal(err)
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Addr:              env("LISTEN_ADDR", "127.0.0.1:8080"),
		Handler:           api.New(acp.Client{Binary: binary}, key, timeout, limit),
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
	log.Printf("Kiro ACP proxy listening on %s (limit=%d, timeout=%s)", srv.Addr, limit, timeout)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}
