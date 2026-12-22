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
	"sync/atomic"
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := &http.Server{Addr: cfg.Listen, Handler: NewGateway(cfg, store, events).Handler(), ReadHeaderTimeout: 10 * time.Second}
	drained := drainOn(ctx, server, cfg.DrainDelay, func(last context.Context) {
		events.Close(last)
		_ = stopTracing(last)
	})
	slog.Info("listening", "address", cfg.Listen)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
	<-drained // ListenAndServe returns when draining starts, not when it is done
}

// drainOn stops a server without failing a request, once the context ends.
//
// Clients keep connections open and reuse them. A server that simply stops closes a connection in the
// very moment a client is sending its next request on it. So for a while it goes on serving, and asks
// each client to open a new connection next time, which will lead to another server. Only then does it
// stop accepting, let running answers finish, and call last.
func drainOn(ctx context.Context, server *http.Server, delay time.Duration, last func(context.Context)) (drained chan struct{}) {
	var draining atomic.Bool
	next := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if draining.Load() {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
	drained = make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		draining.Store(true)
		time.Sleep(delay)
		deadline, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = server.Shutdown(deadline)
		last(deadline)
	}()
	return drained
}
