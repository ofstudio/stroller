// Package main starts the Stroller HTTP server.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ofstudio/stroller/internal/app"
	"github.com/ofstudio/stroller/internal/config"
)

// main runs the server until an interrupt or termination signal requests shutdown.
func main() {
	log := slog.Default()
	log.Info("[app] starting", "version", config.Version())
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := app.Run(ctx, log); err != nil {
		log.Error("[app] server failed", "error", err)
		os.Exit(1)
	}
	log.Info("[app] stopped")
}
