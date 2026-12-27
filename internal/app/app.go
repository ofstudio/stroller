// Package app coordinates server startup and graceful shutdown.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ofstudio/stroller/internal/config"
	"github.com/ofstudio/stroller/internal/recorder"
	"github.com/ofstudio/stroller/internal/storage"
	"github.com/ofstudio/stroller/internal/web"
)

// Run serves Stroller on port 8080 until ctx is canceled.
func Run(ctx context.Context, log *slog.Logger) error {
	return serve(ctx, ":8080", log)
}

// serve opens the recording directory and drains HTTP requests before stopping recordings.
func serve(ctx context.Context, addr string, log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	store, err := storage.Open(cfg.Dir)
	if err != nil {
		return fmt.Errorf("open recording directory: %w", err)
	}
	defer store.Close()
	log.Info("[storage] recording directory ready", "dir", cfg.Dir, "min_free_bytes", cfg.MinFree)
	if cfg.InsecureCookie {
		log.Warn("[auth] session cookies allowed over HTTP")
	}
	manager := recorder.New(store, cfg.MinFree, log)
	defer manager.Close()
	srv := http.Server{
		Addr:              addr,
		Handler:           web.Handler(cfg.Account, manager, !cfg.InsecureCookie, cfg.SiteName, log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Info("[http] server listening", "addr", listener.Addr().String())
	result := make(chan error, 1)
	// Forward listener failures even if shutdown has already started.
	go func() { result <- srv.Serve(listener) }()

	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		log.Info("[app] shutting down", "reason", context.Cause(ctx))
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(stop); err != nil {
			log.Warn("[http] forcing connections closed", "error", err)
			return srv.Close()
		}
		log.Info("[http] server stopped")
		return nil
	}
}
