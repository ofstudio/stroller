// Package app coordinates server startup and graceful shutdown.
package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/ofstudio/stroller/internal/config"
	"github.com/ofstudio/stroller/internal/recorder"
	"github.com/ofstudio/stroller/internal/storage"
	"github.com/ofstudio/stroller/internal/web"
)

// Run serves Stroller on port 8080 until ctx is canceled.
func Run(ctx context.Context) error {
	return serve(ctx, ":8080")
}

// serve opens the recording directory and drains HTTP requests before stopping recordings.
func serve(ctx context.Context, addr string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := storage.Open(cfg.Dir)
	if err != nil {
		return err
	}
	defer store.Close()
	manager := recorder.New(store, cfg.MinFree)
	defer manager.Close()
	srv := http.Server{
		Addr:              addr,
		Handler:           web.Handler(cfg.Account, manager, !cfg.InsecureCookie),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	result := make(chan error, 1)
	// Forward listener failures even if shutdown has already started.
	go func() { result <- srv.ListenAndServe() }()
	slog.Info("starting", "version", config.Version(), "addr", addr)
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(stop); err != nil {
			return srv.Close()
		}
		return nil
	}
}
