package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ricky16x/deferra/internal/ledger"
	"github.com/ricky16x/deferra/internal/pgxx"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8084"
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://ledger_svc:ledger_pass@localhost:5432/ledger_db?sslmode=disable"
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	slog.Info("starting ledger-service", "port", port)

	// Connect to ledger_db
	pgConfig := pgxx.Config{URL: dbURL}
	pool, err := pgxx.NewPool(ctx, pgConfig)
	if err != nil {
		slog.Error("failed to connect to ledger_db", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	slog.Info("connected to ledger_db")

	store := ledger.NewPGStore(pool)
	handler := ledger.NewHandler(store)

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      handler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("ledger-service listening", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		slog.Error("ledger-service server error", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		slog.Info("shutting down ledger-service")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Error("graceful shutdown failed", "error", err)
		}
		slog.Info("ledger-service stopped")
	}
}
