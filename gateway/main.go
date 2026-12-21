// Conduit's request path: an OpenAI-compatible gateway in front of several model servers.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	path := flag.String("config", "conduit.yaml", "configuration file")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	cfg, err := LoadConfig(*path)
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	store, err := openStore(cfg.RedisURL)
	if err != nil {
		slog.Error("invalid redis_url", "error", err)
		os.Exit(1)
	}
	events, err := openEvents(cfg.KafkaBrokers)
	if err != nil {
		slog.Error("invalid kafka_brokers", "error", err)
		os.Exit(1)
	}
	stopTracing, err := startTracing(context.Background())
	if err != nil {
		slog.Error("tracing could not start", "error", err)
		os.Exit(1)
	}
	server := &http.Server{Addr: cfg.Listen, Handler: NewGateway(cfg, store, events).Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		drain, cancel := context.WithTimeout(context.Background(), 60*time.Second) // let running answers finish
		defer cancel()
		_ = server.Shutdown(drain)
		events.Close(drain)
		_ = stopTracing(drain)
	}()
	slog.Info("listening", "address", cfg.Listen)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
	<-drained // ListenAndServe returns when draining starts, not when it is done
}
