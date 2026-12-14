package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/kafkax"
	"github.com/ricky16x/deferra/internal/money"
	"github.com/ricky16x/deferra/internal/pgxx"
)

// OutboxRecord represents an unpublished outbox row from PostgreSQL.
type OutboxRecord struct {
	ID       int64
	Topic    string
	EventKey string
	Payload  []byte
}

// OutboxStore defines database operations for the outbox relayer.
type OutboxStore interface {
	FetchUnpublished(ctx context.Context, limit int) ([]OutboxRecord, error)
	MarkPublished(ctx context.Context, id int64) error
}

// PGOutboxStore implements OutboxStore using pgxpool.
type PGOutboxStore struct {
	pool *pgxpool.Pool
}

func NewPGOutboxStore(pool *pgxpool.Pool) *PGOutboxStore {
	return &PGOutboxStore{pool: pool}
}

func (s *PGOutboxStore) FetchUnpublished(ctx context.Context, limit int) ([]OutboxRecord, error) {
	query := `
		SELECT id, topic, event_key, payload
		FROM outbox
		WHERE published_at IS NULL
		ORDER BY id ASC
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`
	rows, err := s.pool.Query(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []OutboxRecord
	for rows.Next() {
		var rec OutboxRecord
		if err := rows.Scan(&rec.ID, &rec.Topic, &rec.EventKey, &rec.Payload); err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return records, rows.Err()
}

func (s *PGOutboxStore) MarkPublished(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE outbox SET published_at = NOW() WHERE id = $1`, id)
	return err
}

// RelayBatchTx claims unpublished rows with FOR UPDATE SKIP LOCKED inside a real transaction,
// publishes them to Kafka, and marks them published before committing.
func (s *PGOutboxStore) RelayBatchTx(ctx context.Context, producer kafkax.Producer, limit int) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT id, topic, event_key, payload
		FROM outbox
		WHERE published_at IS NULL
		ORDER BY id ASC
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`, limit)
	if err != nil {
		return 0, err
	}

	var records []OutboxRecord
	for rows.Next() {
		var rec OutboxRecord
		if err := rows.Scan(&rec.ID, &rec.Topic, &rec.EventKey, &rec.Payload); err != nil {
			rows.Close()
			return 0, err
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(records) == 0 {
		return 0, nil
	}

	published := 0
	for _, rec := range records {
		if err := producer.Publish(ctx, rec.Topic, rec.EventKey, rec.Payload); err != nil {
			_ = tx.Commit(ctx)
			return published, fmt.Errorf("publish outbox record %d: %w", rec.ID, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE outbox SET published_at = NOW() WHERE id = $1`, rec.ID); err != nil {
			return published, fmt.Errorf("mark published outbox record %d: %w", rec.ID, err)
		}
		published++
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return published, nil
}

// MemOutboxStore is an in-memory outbox store for testing.
type MemOutboxStore struct {
	mu      sync.Mutex
	records []OutboxRecord
	marked  map[int64]bool
}

func NewMemOutboxStore(records []OutboxRecord) *MemOutboxStore {
	return &MemOutboxStore{
		records: records,
		marked:  make(map[int64]bool),
	}
}

func (m *MemOutboxStore) FetchUnpublished(_ context.Context, limit int) ([]OutboxRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []OutboxRecord
	for _, r := range m.records {
		if !m.marked[r.ID] {
			out = append(out, r)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *MemOutboxStore) MarkPublished(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marked[id] = true
	return nil
}

func (m *MemOutboxStore) IsMarked(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.marked[id]
}

// RelayBatch fetches unpublished outbox records and publishes them to Kafka.
// It guarantees at-least-once delivery: if publishing fails, the record is NOT marked published.
func RelayBatch(ctx context.Context, store OutboxStore, producer kafkax.Producer, limit int) (int, error) {
	if txRelayer, ok := store.(interface {
		RelayBatchTx(ctx context.Context, producer kafkax.Producer, limit int) (int, error)
	}); ok {
		return txRelayer.RelayBatchTx(ctx, producer, limit)
	}
	records, err := store.FetchUnpublished(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("outbox fetch: %w", err)
	}
	if len(records) == 0 {
		return 0, nil
	}

	published := 0
	for _, rec := range records {
		if err := producer.Publish(ctx, rec.Topic, rec.EventKey, rec.Payload); err != nil {
			return published, fmt.Errorf("publish outbox record %d: %w", rec.ID, err)
		}
		if err := store.MarkPublished(ctx, rec.ID); err != nil {
			return published, fmt.Errorf("mark published outbox record %d: %w", rec.ID, err)
		}
		published++
	}
	return published, nil
}

// OutboxRelayer continuously polls and relays outbox records to Kafka topics.
type OutboxRelayer struct {
	store    OutboxStore
	producer kafkax.Producer
	interval time.Duration
	name     string
	delayMs  atomic.Int64
}

func NewOutboxRelayer(name string, store OutboxStore, producer kafkax.Producer, interval time.Duration) *OutboxRelayer {
	return &OutboxRelayer{
		name:     name,
		store:    store,
		producer: producer,
		interval: interval,
	}
}

func (r *OutboxRelayer) SetDelay(d time.Duration) {
	r.delayMs.Store(d.Milliseconds())
}

func (r *OutboxRelayer) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if d := r.delayMs.Load(); d > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Duration(d) * time.Millisecond):
				}
			}
			count, err := RelayBatch(ctx, r.store, r.producer, 50)
			if err != nil {
				slog.Warn("outbox relay error", "relayer", r.name, "error", err)
			} else if count > 0 {
				slog.Debug("relayed outbox records", "relayer", r.name, "count", count)
			}
		}
	}
}

// errPermanent marks furnish failures that a retry cannot fix.
var errPermanent = errors.New("permanent failure")

// BureauFurnisher consumes bureau.furnish events and updates bureau records via HTTP or Store.
type BureauFurnisher struct {
	bureauURL  string
	httpClient *http.Client
	direct     bureau.Store // used in unit tests if bureauURL is empty
}

func NewBureauFurnisher(bureauURL string, client *http.Client) *BureauFurnisher {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &BureauFurnisher{
		bureauURL:  strings.TrimRight(bureauURL, "/"),
		httpClient: client,
	}
}

func NewDirectBureauFurnisher(store bureau.Store) *BureauFurnisher {
	return &BureauFurnisher{
		direct: store,
	}
}

// ProcessEvent parses the message and posts the appropriate FurnishRequest to bureau-service.
func (f *BureauFurnisher) ProcessEvent(ctx context.Context, msg kafkax.Message) error {
	var payload map[string]any
	if err := json.Unmarshal(msg.Payload, &payload); err != nil {
		return fmt.Errorf("%w: invalid json payload: %w", errPermanent, err)
	}

	panHash := ""
	if ph, ok := payload["pan_hash"].(string); ok && ph != "" {
		panHash = ph
	} else if len(msg.Key) == 64 {
		panHash = msg.Key
	} else if cid, ok := payload["customer_id"].(string); ok && cid != "" {
		panHash = cid
	} else if msg.Key != "" {
		panHash = msg.Key
	}

	if panHash == "" {
		return fmt.Errorf("%w: bureau furnish: missing pan_hash in message key and payload", errPermanent)
	}

	// Build FurnishRequest with sensible defaults
	req := bureau.FurnishRequest{
		PANHash: panHash,
		Lender:  "deferra",
		Type:    "bnpl",
		Status:  "active",
		Source:  "run",
	}

	// Check if this is already a direct FurnishRequest payload
	if status, ok := payload["status"].(string); ok && status != "" {
		req.Status = status
		if lender, ok := payload["lender"].(string); ok && lender != "" {
			req.Lender = lender
		}
		if t, ok := payload["type"].(string); ok && t != "" {
			req.Type = t
		}
		if dpd, ok := payload["dpd"].(float64); ok {
			req.DPD = int(dpd)
		}
		if mp, ok := payload["missed_payments"].(float64); ok {
			req.MissedPayments = int(mp)
		}
		if sanc, ok := payload["sanctioned"].(float64); ok {
			req.Sanctioned = money.Money(int64(sanc))
		}
		if out, ok := payload["outstanding"].(float64); ok {
			req.Outstanding = money.Money(int64(out))
		}
		if emi, ok := payload["emi"].(float64); ok {
			req.EMI = money.Money(int64(emi))
		}
	} else {
		// Event-based mapping per Spec Sections 2.6, 5.3 & 8
		eventName, _ := payload["event"].(string)
		switch eventName {
		case "customer.defaulted":
			req.Status = "defaulted"
			req.DPD = 90
			if dpd, ok := payload["dpd"].(float64); ok {
				req.DPD = int(dpd)
			}
			req.MissedPayments = 3

		case "customer.delinquent":
			req.Status = "delinquent"
			req.DPD = 30
			if dpd, ok := payload["dpd"].(float64); ok {
				req.DPD = int(dpd)
			}
			req.MissedPayments = 1

		case "loan.closed":
			req.Status = "closed"
			req.Outstanding = 0
			req.DPD = 0

		case "repayment", "installment.collected":
			req.Status = "active"
			if out, ok := payload["outstanding"].(float64); ok {
				req.Outstanding = money.Money(int64(out))
			}

		default:
			// Default active tradeline update
			req.Status = "active"
		}
	}

	if f.direct != nil {
		return f.direct.Furnish(ctx, req)
	}

	// HTTP POST /v1/furnish
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal furnish request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, f.bureauURL+"/v1/furnish", bytes.NewReader(reqBytes))
	if err != nil {
		return fmt.Errorf("create furnish http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := f.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("bureau furnish http error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		err := fmt.Errorf("bureau furnish failed with status %d: %s", resp.StatusCode, string(respBody))
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return fmt.Errorf("%w: %w", errPermanent, err)
		}
		return err
	}

	return nil
}

// ProcessWithRetry processes msg, retrying transient failures with backoff until ctx ends.
// Returning nil lets the consumer commit the offset, so only permanent failures are skipped;
// giving up on a bureau outage would lose the default or delinquency for good.
func (f *BureauFurnisher) ProcessWithRetry(ctx context.Context, msg kafkax.Message, initialBackoff time.Duration) error {
	backoff := initialBackoff
	for {
		err := f.ProcessEvent(ctx, msg)
		if err == nil {
			return nil
		}
		if errors.Is(err, errPermanent) {
			slog.Error("skipping bureau furnish message", "key", msg.Key, "offset", msg.Offset, "error", err)
			return nil
		}
		slog.Warn("bureau furnish failed, will retry", "key", msg.Key, "offset", msg.Offset, "backoff", backoff, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8087"
	}

	lendingDBURL := os.Getenv("LENDING_DB_URL")
	if lendingDBURL == "" {
		lendingDBURL = "postgres://lending_svc:lending_pass@localhost:5432/lending_db?sslmode=disable"
	}

	decisionDBURL := os.Getenv("DECISION_DB_URL")
	if decisionDBURL == "" {
		decisionDBURL = "postgres://decision_svc:decision_pass@localhost:5432/decision_db?sslmode=disable"
	}

	kafkaBrokers := os.Getenv("KAFKA_BROKERS")
	if kafkaBrokers == "" {
		kafkaBrokers = "localhost:9092"
	}
	brokers := strings.Split(kafkaBrokers, ",")

	bureauURL := os.Getenv("BUREAU_URL")
	if bureauURL == "" {
		bureauURL = "http://localhost:8083"
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	slog.Info("starting events service (outbox relay & bureau furnisher)", "port", port, "kafka_brokers", kafkaBrokers, "bureau_url", bureauURL)

	// Connect to Kafka producer
	producer, err := kafkax.NewFranzProducer(brokers)
	if err != nil {
		slog.Error("failed to connect kafka producer", "error", err)
		os.Exit(1)
	}
	defer producer.Close()

	// Connect to lending_db
	lendingPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: lendingDBURL})
	if err != nil {
		slog.Error("failed to connect to lending_db", "error", err)
		os.Exit(1)
	}
	defer lendingPool.Close()

	// Start Outbox Relayer for lending_db
	lendingStore := NewPGOutboxStore(lendingPool)
	lendingRelayer := NewOutboxRelayer("lending", lendingStore, producer, 100*time.Millisecond)
	go func() {
		if err := lendingRelayer.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("lending outbox relayer stopped", "error", err)
		}
	}()

	// Connect to decision_db if available
	var decisionRelayer *OutboxRelayer
	decisionPool, err := pgxx.NewPool(ctx, pgxx.Config{URL: decisionDBURL})
	if err == nil {
		defer decisionPool.Close()
		decisionStore := NewPGOutboxStore(decisionPool)
		decisionRelayer = NewOutboxRelayer("decision", decisionStore, producer, 100*time.Millisecond)
		go func() {
			if err := decisionRelayer.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("decision outbox relayer stopped", "error", err)
			}
		}()
	} else {
		slog.Warn("skipping decision_db outbox relayer", "error", err)
	}

	// Start Bureau Furnisher consumer on bureau.furnish topic
	consumer, err := kafkax.NewFranzConsumer(brokers, "deferra-bureau-furnisher", []string{kafkax.TopicBureauFurnish})
	if err != nil {
		slog.Error("failed to create bureau furnish kafka consumer", "error", err)
		os.Exit(1)
	}
	defer consumer.Close()

	furnisher := NewBureauFurnisher(bureauURL, nil)
	go func() {
		slog.Info("starting bureau furnisher consumer", "topic", kafkax.TopicBureauFurnish)
		err := consumer.Consume(ctx, func(msgCtx context.Context, msg kafkax.Message) error {
			return furnisher.ProcessWithRetry(msgCtx, msg, 500*time.Millisecond)
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("bureau furnisher consumer stopped", "error", err)
		}
	}()

	// HTTP Server for health endpoints
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /admin/delay", func(w http.ResponseWriter, r *http.Request) {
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

		var req struct {
			DelayMs int64 `json:"delay_ms"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}

		lendingRelayer.SetDelay(time.Duration(req.DelayMs) * time.Millisecond)
		if decisionRelayer != nil {
			decisionRelayer.SetDelay(time.Duration(req.DelayMs) * time.Millisecond)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "delay_ms": req.DelayMs})
	})

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("events service listening", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		slog.Error("events server error", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		slog.Info("shutting down events service")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownCtx)
		slog.Info("events service stopped")
	}
}
