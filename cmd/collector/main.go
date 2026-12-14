package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ricky16x/deferra/internal/lending"
	"github.com/ricky16x/deferra/internal/pgxx"
	"github.com/ricky16x/deferra/internal/simclock"
)

type ClockResponse struct {
	BaseReal   time.Time `json:"base_real"`
	BaseSim    time.Time `json:"base_sim"`
	CurrentSim time.Time `json:"current_sim"`
	Speed      int       `json:"speed"`
	Paused     bool      `json:"paused"`
	LagSeconds float64   `json:"lag_seconds"`
}

// advanceTimeout bounds one fast-forward request.
const advanceTimeout = 5 * time.Minute

func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty duration")
	}
	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "D") {
		daysStr := s[:len(s)-1]
		days, err := strconv.Atoi(daysStr)
		if err != nil {
			return 0, fmt.Errorf("invalid day duration: %w", err)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	clockStartFlag := flag.String("clock-start", "", "Initial simulated start time (RFC3339)")
	clockSpeedFlag := flag.Int("clock-speed", 0, "Initial clock speed (simulated seconds per real second)")
	flag.Parse()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8086"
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

	slog.Info("starting collector service", "port", port, "ledger_url", ledgerURL)

	// Connect to lending_db
	pgConfig := pgxx.Config{URL: dbURL}
	pool, err := pgxx.NewPool(ctx, pgConfig)
	if err != nil {
		slog.Error("failed to connect to lending_db", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	slog.Info("connected to lending_db")

	clock := simclock.NewDBClock(pool)
	store := lending.NewPGStore(pool)
	ledgerClient := lending.NewHTTPLedgerClient(ledgerURL)
	collector := lending.NewCollector(store, ledgerClient, clock)
	if os.Getenv("DEBIT_FAILURES") != "off" {
		collector.SetFailDebitFunc(lending.SimulateDebitFailures)
		slog.Info("simulating debit failures (set DEBIT_FAILURES=off to disable)")
	}

	// Initialize clock settings if provided via CLI flags or env vars
	if *clockStartFlag != "" {
		if startTime, err := time.Parse(time.RFC3339, *clockStartFlag); err == nil {
			_ = pool.QueryRow(ctx, `
				INSERT INTO sim_clock (id, base_real_ts, base_sim_ts, speed, paused, updated_at)
				VALUES (1, NOW(), $1, 1, false, NOW())
				ON CONFLICT (id) DO UPDATE SET
					base_real_ts = NOW(),
					base_sim_ts = EXCLUDED.base_sim_ts,
					updated_at = NOW()
			`, startTime).Scan()
			slog.Info("initialized clock start time", "start", startTime)
		}
	}

	initialSpeed := *clockSpeedFlag
	if initialSpeed == 0 {
		if envSpeed := os.Getenv("CLOCK_SPEED"); envSpeed != "" {
			initialSpeed, _ = strconv.Atoi(envSpeed)
		}
	}
	if initialSpeed > 0 {
		_ = clock.SetSpeed(ctx, initialSpeed)
		slog.Info("configured initial clock speed", "speed", initialSpeed)
	}

	// HTTP routes for clock control and monitoring
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /v1/clock", func(w http.ResponseWriter, r *http.Request) {
		info, err := clock.GetInfo(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		lag, _ := collector.CalculateLag(r.Context(), info.CurrentSim)

		resp := ClockResponse{
			BaseReal:   info.BaseReal,
			BaseSim:    info.BaseSim,
			CurrentSim: info.CurrentSim,
			Speed:      info.Speed,
			Paused:     info.Paused,
			LagSeconds: lag.Seconds(),
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("POST /v1/clock/speed", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Speed int `json:"speed"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if req.Speed < 0 {
			http.Error(w, "speed must be non-negative", http.StatusBadRequest)
			return
		}

		if err := clock.SetSpeed(r.Context(), req.Speed); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		info, _ := clock.GetInfo(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(info)
	})

	mux.HandleFunc("POST /v1/clock/advance", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Duration        string  `json:"duration"`
			DurationSeconds float64 `json:"duration_seconds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}

		var d time.Duration
		if req.Duration != "" {
			var err error
			d, err = parseDuration(req.Duration)
			if err != nil {
				http.Error(w, "invalid duration: "+err.Error(), http.StatusBadRequest)
				return
			}
		} else if req.DurationSeconds > 0 {
			d = time.Duration(req.DurationSeconds * float64(time.Second))
		} else {
			http.Error(w, "duration or duration_seconds must be specified", http.StatusBadRequest)
			return
		}

		info, err := clock.GetInfo(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// A long jump sweeps many days. Finish it even if the caller gives up: stopping halfway
		// would leave items processed ahead of the clock. Lift the server's write timeout too.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(advanceTimeout))
		ffCtx, ffCancel := context.WithTimeout(context.WithoutCancel(r.Context()), advanceTimeout)
		defer ffCancel()

		targetTime := info.CurrentSim.Add(d)
		if err := collector.FastForward(ffCtx, targetTime); err != nil {
			http.Error(w, "fast-forward failed: "+err.Error(), http.StatusInternalServerError)
			return
		}

		updatedInfo, _ := clock.GetInfo(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(updatedInfo)
	})

	mux.HandleFunc("POST /v1/clock/pause", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Paused bool `json:"paused"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}

		if err := clock.SetPaused(r.Context(), req.Paused); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		info, _ := clock.GetInfo(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(info)
	})

	mux.HandleFunc("POST /v1/collector/run", func(w http.ResponseWriter, r *http.Request) {
		info, err := clock.GetInfo(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := collector.Step(r.Context(), info.CurrentSim); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		lag, _ := collector.CalculateLag(r.Context(), info.CurrentSim)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "ok",
			"current_sim": info.CurrentSim,
			"lag_seconds": lag.Seconds(),
		})
	})

	mux.HandleFunc("POST /admin/kill", func(w http.ResponseWriter, r *http.Request) {
		if adminToken := os.Getenv("ADMIN_TOKEN"); adminToken != "" {
			token := r.Header.Get("X-Admin-Token")
			if token == "" {
				auth := r.Header.Get("Authorization")
				if strings.HasPrefix(auth, "Bearer ") {
					token = strings.TrimPrefix(auth, "Bearer ")
				}
			}
			if token != adminToken {
				http.Error(w, "unauthorized: valid admin token required", http.StatusUnauthorized)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "killed", "service": "collector"})

		go func() {
			time.Sleep(100 * time.Millisecond)
			slog.Warn("collector service received hard kill instruction")
			os.Exit(1)
		}()
	})

	// Background ticker for scheduled collections and free period ends
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				info, err := clock.GetInfo(ctx)
				if err != nil || info.Paused {
					continue
				}

				if err := collector.CatchUp(ctx, info.CurrentSim); err != nil {
					slog.Warn("collector step error", "error", err)
				}

				lag, err := collector.CalculateLag(ctx, info.CurrentSim)
				if err == nil && lag > 10*time.Second {
					slog.Warn("collector lag detected", "lag", lag.String())
				}
			}
		}
	}()

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("collector listening", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		slog.Error("collector server error", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		slog.Info("shutting down collector service")
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShutdown()
		_ = server.Shutdown(shutdownCtx)
	}
}
