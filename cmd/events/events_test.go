package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ricky16x/deferra/internal/bureau"
	"github.com/ricky16x/deferra/internal/kafkax"
	"github.com/ricky16x/deferra/internal/money"
)

// TestOutboxRelayBatch verifies:
// Unpublished records are fetched, published to the correct topic with key, and marked published.
func TestOutboxRelayBatch(t *testing.T) {
	ctx := context.Background()
	bus := kafkax.NewMemoryBus()
	defer bus.Close()

	records := []OutboxRecord{
		{
			ID:       1,
			Topic:    kafkax.TopicLoanEvents,
			EventKey: "loan_1",
			Payload:  []byte(`{"event":"loan.created","loan_id":1}`),
		},
		{
			ID:       2,
			Topic:    kafkax.TopicInstallmentEvents,
			EventKey: "loan_1",
			Payload:  []byte(`{"event":"installment.due","loan_id":1,"seq":1}`),
		},
	}

	store := NewMemOutboxStore(records)

	count, err := RelayBatch(ctx, store, bus, 10)
	if err != nil {
		t.Fatalf("unexpected error in RelayBatch: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 published records, got %d", count)
	}

	// Verify both records are marked published
	if !store.IsMarked(1) || !store.IsMarked(2) {
		t.Errorf("expected records 1 and 2 to be marked published")
	}

	// Verify messages arrived on memory bus
	loanMsgs := bus.GetMessages(kafkax.TopicLoanEvents)
	if len(loanMsgs) != 1 {
		t.Fatalf("expected 1 message in loan.events, got %d", len(loanMsgs))
	}
	if loanMsgs[0].Key != "loan_1" {
		t.Errorf("expected key loan_1, got %s", loanMsgs[0].Key)
	}

	instMsgs := bus.GetMessages(kafkax.TopicInstallmentEvents)
	if len(instMsgs) != 1 {
		t.Fatalf("expected 1 message in installment.events, got %d", len(instMsgs))
	}

	// Next batch should find 0 unpublished records
	count2, err := RelayBatch(ctx, store, bus, 10)
	if err != nil {
		t.Fatalf("second batch failed: %v", err)
	}
	if count2 != 0 {
		t.Errorf("expected 0 records in second batch, got %d", count2)
	}
}

// TestOutboxRelayFailureResilience verifies:
// If Kafka publish fails, the outbox record is NOT marked published, so it will be retried without loss.
func TestOutboxRelayFailureResilience(t *testing.T) {
	ctx := context.Background()
	bus := kafkax.NewMemoryBus()
	defer bus.Close()

	records := []OutboxRecord{
		{
			ID:       42,
			Topic:    kafkax.TopicLoanEvents,
			EventKey: "loan_42",
			Payload:  []byte(`{"event":"loan.created","loan_id":42}`),
		},
	}
	store := NewMemOutboxStore(records)

	// Inject publish failure
	bus.SetFailNextPublish(true)

	count, err := RelayBatch(ctx, store, bus, 10)
	if err == nil {
		t.Fatalf("expected publish failure, got nil error")
	}
	if count != 0 {
		t.Errorf("expected 0 published records on failure, got %d", count)
	}

	// Verify record 42 was NOT marked published
	if store.IsMarked(42) {
		t.Errorf("record 42 was prematurely marked published despite failure")
	}

	// Retry without failure: should succeed and mark published
	countRetry, err := RelayBatch(ctx, store, bus, 10)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if countRetry != 1 {
		t.Errorf("expected 1 published record on retry, got %d", countRetry)
	}
	if !store.IsMarked(42) {
		t.Errorf("record 42 not marked published after successful retry")
	}
}

// TestBureauFurnisher_StatusEventsAndScoreUpdate verifies:
// Delinquency and default events update bureau records and degrade credit scores.
func TestBureauFurnisher_StatusEventsAndScoreUpdate(t *testing.T) {
	ctx := context.Background()
	bureauStore := bureau.NewMemStore()

	// Seed prime individual with score 780
	pan := "ABCDE1234F"
	panHash := bureau.HashPAN(pan)

	ind := bureau.Individual{
		PANHash:   panHash,
		PAN:       pan,
		Name:      "Rahul Sharma",
		DOB:       time.Date(1990, 5, 1, 0, 0, 0, 0, time.UTC),
		Mobile:    "9876543210",
		Score:     780,
		Archetype: bureau.ArchetypePrime,
	}
	_ = bureauStore.SeedIndividual(ctx, ind, nil, nil)

	furnisher := NewDirectBureauFurnisher(bureauStore)

	// 1. Process customer.delinquent event
	delinquentMsg := kafkax.Message{
		Topic: kafkax.TopicBureauFurnish,
		Key:   panHash,
		Payload: []byte(`{
			"event": "customer.delinquent",
			"customer_id": "` + panHash + `",
			"loan_id": 1001,
			"dpd": 30
		}`),
	}
	if err := furnisher.ProcessEvent(ctx, delinquentMsg); err != nil {
		t.Fatalf("failed to process delinquent event: %v", err)
	}

	rep1, err := bureauStore.GetReport(ctx, panHash, "audit_tok", "test")
	if err != nil {
		t.Fatalf("failed to get report: %v", err)
	}
	if rep1.Summary.WorstDPD12m != 30 {
		t.Errorf("expected worst DPD 30 after delinquency, got %d", rep1.Summary.WorstDPD12m)
	}

	// 2. Process customer.defaulted event
	defaultMsg := kafkax.Message{
		Topic: kafkax.TopicBureauFurnish,
		Key:   panHash,
		Payload: []byte(`{
			"event": "customer.defaulted",
			"customer_id": "` + panHash + `",
			"loan_id": 1001,
			"dpd": 90
		}`),
	}
	if err := furnisher.ProcessEvent(ctx, defaultMsg); err != nil {
		t.Fatalf("failed to process defaulted event: %v", err)
	}

	rep2, err := bureauStore.GetReport(ctx, panHash, "audit_tok", "test")
	if err != nil {
		t.Fatalf("failed to get report: %v", err)
	}
	if !rep2.Summary.HasActiveDefault {
		t.Errorf("expected HasActiveDefault to be true after default")
	}
	if rep2.Score > 500 {
		t.Errorf("expected score to degrade below 500 after default, got %d", rep2.Score)
	}
	if rep2.Archetype != bureau.ArchetypeSubprime {
		t.Errorf("expected archetype subprime after default, got %s", rep2.Archetype)
	}
}

// TestBureauFurnisher_DuplicateDeliveryIdempotency verifies:
// Repeated delivery of the same furnish event updates the existing tradeline without duplicate records.
func TestBureauFurnisher_DuplicateDeliveryIdempotency(t *testing.T) {
	ctx := context.Background()
	bureauStore := bureau.NewMemStore()

	pan := "XYZAB9876C"
	panHash := bureau.HashPAN(pan)

	ind := bureau.Individual{
		PANHash:   panHash,
		PAN:       pan,
		Name:      "Priya Patel",
		DOB:       time.Date(1992, 8, 15, 0, 0, 0, 0, time.UTC),
		Mobile:    "9876543211",
		Score:     720,
		Archetype: bureau.ArchetypeNearPrime,
	}
	_ = bureauStore.SeedIndividual(ctx, ind, nil, nil)

	furnisher := NewDirectBureauFurnisher(bureauStore)

	msg := kafkax.Message{
		Topic: kafkax.TopicBureauFurnish,
		Key:   panHash,
		Payload: []byte(`{
			"event": "customer.delinquent",
			"pan_hash": "` + panHash + `",
			"dpd": 35
		}`),
	}

	// Deliver 3 times
	for i := 0; i < 3; i++ {
		if err := furnisher.ProcessEvent(ctx, msg); err != nil {
			t.Fatalf("delivery %d failed: %v", i+1, err)
		}
	}

	rep, err := bureauStore.GetReport(ctx, panHash, "audit_tok", "test")
	if err != nil {
		t.Fatalf("failed to get report: %v", err)
	}

	// Exactly 1 tradeline must exist for lender 'deferra'
	var deferraTradelines []bureau.Tradeline
	for _, tl := range rep.Tradelines {
		if tl.Lender == "deferra" {
			deferraTradelines = append(deferraTradelines, tl)
		}
	}

	if len(deferraTradelines) != 1 {
		t.Errorf("expected exactly 1 tradeline despite 3 deliveries, got %d", len(deferraTradelines))
	}
}

// TestBureauFurnisher_HTTPIntegration verifies:
// Furnisher successfully posts to an HTTP bureau-service endpoint.
func TestBureauFurnisher_HTTPIntegration(t *testing.T) {
	bureauStore := bureau.NewMemStore()
	handler := bureau.NewHandler(bureauStore)
	server := httptest.NewServer(handler)
	defer server.Close()

	furnisher := NewBureauFurnisher(server.URL, server.Client())

	pan := "KLMNO5432D"
	panHash := bureau.HashPAN(pan)

	ind := bureau.Individual{
		PANHash:   panHash,
		Name:      "Amit Roy",
		DOB:       time.Date(1985, 1, 1, 0, 0, 0, 0, time.UTC),
		Mobile:    "9111122222",
		Score:     750,
		Archetype: bureau.ArchetypePrime,
	}
	_ = bureauStore.SeedIndividual(context.Background(), ind, nil, nil)

	reqPayload := bureau.FurnishRequest{
		PANHash:     panHash,
		Lender:      "deferra",
		Type:        "bnpl",
		Sanctioned:  money.FromPaise(1500000),
		Outstanding: money.FromPaise(1000000),
		EMI:         money.FromPaise(500000),
		Status:      "active",
		DPD:         0,
	}
	payloadBytes, _ := json.Marshal(reqPayload)

	msg := kafkax.Message{
		Topic:   kafkax.TopicBureauFurnish,
		Key:     panHash,
		Payload: payloadBytes,
	}

	if err := furnisher.ProcessEvent(context.Background(), msg); err != nil {
		t.Fatalf("HTTP furnish process failed: %v", err)
	}

	rep, err := bureauStore.GetReport(context.Background(), panHash, "audit_tok", "test")
	if err != nil {
		t.Fatalf("failed to get report: %v", err)
	}
	if len(rep.Tradelines) != 1 {
		t.Fatalf("expected 1 tradeline, got %d", len(rep.Tradelines))
	}
	if rep.Tradelines[0].Outstanding != money.FromPaise(1000000) {
		t.Errorf("expected outstanding 1000000, got %d", rep.Tradelines[0].Outstanding)
	}
}

// TestBureauFurnisher_ResolvesCustomerID verifies that events carrying lending's customer ID
// ("cust_" + PAN hash prefix), as the collector emits them, reach the right individual.
func TestBureauFurnisher_ResolvesCustomerID(t *testing.T) {
	ctx := context.Background()
	store := bureau.NewMemStore()
	panHash := bureau.HashPAN("ABCDE1234F")
	_ = store.SeedIndividual(ctx, bureau.Individual{PANHash: panHash, Score: 780, Archetype: bureau.ArchetypePrime}, nil, nil)

	custID := "cust_" + panHash[:10]
	msg := kafkax.Message{Key: custID, Payload: []byte(`{"event":"customer.defaulted","customer_id":"` + custID + `","loan_id":1,"dpd":90}`)}
	if err := NewDirectBureauFurnisher(store).ProcessEvent(ctx, msg); err != nil {
		t.Fatal(err)
	}
	rep, err := store.GetReport(ctx, panHash, "tok", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Summary.HasActiveDefault || rep.Score > 480 {
		t.Errorf("default not recorded: %+v", rep.Summary)
	}
}

// TestBureauFurnisher_RetriesTransientFailures verifies that an outage is retried and a rejected message skipped.
func TestBureauFurnisher_RetriesTransientFailures(t *testing.T) {
	calls := 0
	statuses := []int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusOK, http.StatusNotFound}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(statuses[calls])
		calls++
	}))
	defer srv.Close()
	f := NewBureauFurnisher(srv.URL, srv.Client())
	msg := kafkax.Message{Key: "k", Payload: []byte(`{"event":"customer.defaulted"}`)}

	if err := f.ProcessWithRetry(context.Background(), msg, time.Millisecond); err != nil || calls != 3 {
		t.Fatalf("expected success on third call, got err=%v calls=%d", err, calls)
	}
	if err := f.ProcessWithRetry(context.Background(), msg, time.Millisecond); err != nil || calls != 4 {
		t.Fatalf("expected a 404 to be skipped without retry, got err=%v calls=%d", err, calls)
	}
}
