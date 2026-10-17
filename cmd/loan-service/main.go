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

	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/simclock"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8085"
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://lending_svc:lending_pass@localhost:5432/lending_db?sslmode=disable"
	}

	ledgerURL := os.Getenv("LEDGER_URL")
	if ledgerURL == "" {
		ledgerURL = "http://localhost:8084"
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	slog.Info("starting loan-service", "port", port, "ledger_url", ledgerURL)

	// Connect to lending_db
	pgConfig := pgxx.Config{URL: dbURL}
	pool, err := pgxx.NewPool(ctx, pgConfig)
	if err != nil {
		slog.Error("failed to connect to lending_db", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	slog.Info("connected to lending_db")

	store := lending.NewPGStore(pool)
	ledgerClient := lending.NewHTTPLedgerClient(ledgerURL)
	clock := simclock.NewDBClock(pool)
	svc := lending.NewService(store, ledgerClient, clock)

	// Periodic recovery worker to automatically repair any pending funding loans
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				recovered, err := svc.RecoverPendingLoans(ctx)
				if err != nil {
					slog.Warn("pending loan recovery error", "error", err)
				} else if recovered > 0 {
					slog.Info("recovered pending loans", "count", recovered)
				}
			}
		}
	}()

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      svc.Routes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("loan-service listening", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		slog.Error("loan-service server error", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		slog.Info("shutting down loan-service")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Error("graceful shutdown failed", "error", err)
		}
		slog.Info("loan-service stopped")
	}
}

