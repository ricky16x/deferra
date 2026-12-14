package kafkax

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Standard topic constants per Spec Section 5.3
const (
	TopicLoanEvents        = "loan.events"
	TopicInstallmentEvents = "installment.events"
	TopicDecisionAudit     = "decision.audit"
	TopicBureauFurnish     = "bureau.furnish"
)

// Message represents an event published to or consumed from a Kafka topic.
type Message struct {
	Topic     string    `json:"topic"`
	Key       string    `json:"key"`
	Payload   []byte    `json:"payload"`
	Timestamp time.Time `json:"timestamp"`
	Offset    int64     `json:"offset"`
}

// HandlerFunc processes a consumed Kafka message.
type HandlerFunc func(ctx context.Context, msg Message) error

// Producer interface for publishing events to Kafka topics.
type Producer interface {
	Publish(ctx context.Context, topic, key string, payload []byte) error
	Close() error
}

// Consumer interface for receiving events from Kafka topics.
type Consumer interface {
	Consume(ctx context.Context, handler HandlerFunc) error
	Close() error
}

// FranzProducer implements Producer using twmb/franz-go.
type FranzProducer struct {
	client *kgo.Client
}

// NewFranzProducer creates a Kafka producer connected to seed brokers.
func NewFranzProducer(brokers []string) (*FranzProducer, error) {
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		return nil, fmt.Errorf("kafkax: failed to create franz producer: %w", err)
	}
	return &FranzProducer{client: client}, nil
}

func (p *FranzProducer) Publish(ctx context.Context, topic, key string, payload []byte) error {
	record := &kgo.Record{
		Topic: topic,
		Key:   []byte(key),
		Value: payload,
	}
	return p.client.ProduceSync(ctx, record).FirstErr()
}

func (p *FranzProducer) Close() error {
	p.client.Close()
	return nil
}

// FranzConsumer implements Consumer using twmb/franz-go.
type FranzConsumer struct {
	client *kgo.Client
	topics []string
}

// NewFranzConsumer creates a Kafka consumer group client.
func NewFranzConsumer(brokers []string, groupID string, topics []string) (*FranzConsumer, error) {
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(groupID),
		kgo.ConsumeTopics(topics...),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
	)
	if err != nil {
		return nil, fmt.Errorf("kafkax: failed to create franz consumer: %w", err)
	}
	return &FranzConsumer{client: client, topics: topics}, nil
}

func (c *FranzConsumer) Consume(ctx context.Context, handler HandlerFunc) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		fetches := c.client.PollFetches(ctx)
		if fetches.IsClientClosed() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		// One partition may fail while others deliver. The delivered records must still be handled:
		// the client has already moved past them and would not return them again.
		iter := fetches.RecordIter()
		for !iter.Done() {
			record := iter.Next()
			msg := Message{
				Topic:     record.Topic,
				Key:       string(record.Key),
				Payload:   record.Value,
				Timestamp: record.Timestamp,
				Offset:    record.Offset,
			}
			if err := handler(ctx, msg); err != nil {
				return err
			}
			_ = c.client.CommitRecords(ctx, record)
		}

		if fetches.Err() != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
}

func (c *FranzConsumer) Close() error {
	c.client.Close()
	return nil
}

// MemoryBus provides a concurrent in-memory event bus for hermetic unit and integration testing.
// Supports failure injection (SetFailNextPublish) to verify crash recovery and retry semantics.
type MemoryBus struct {
	mu          sync.RWMutex
	messages    map[string][]Message
	subscribers map[string][]chan Message
	failNext    bool
	closed      bool
}

func NewMemoryBus() *MemoryBus {
	return &MemoryBus{
		messages:    make(map[string][]Message),
		subscribers: make(map[string][]chan Message),
	}
}

func (b *MemoryBus) SetFailNextPublish(fail bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failNext = fail
}

func (b *MemoryBus) Publish(ctx context.Context, topic, key string, payload []byte) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("kafkax: bus closed")
	}
	if b.failNext {
		b.failNext = false
		b.mu.Unlock()
		return errors.New("kafkax: simulated publish failure")
	}

	offset := int64(len(b.messages[topic]))
	msg := Message{
		Topic:     topic,
		Key:       key,
		Payload:   payload,
		Timestamp: time.Now().UTC(),
		Offset:    offset,
	}
	b.messages[topic] = append(b.messages[topic], msg)

	// Copy subscriber channels to dispatch outside lock
	subs := append([]chan Message(nil), b.subscribers[topic]...)
	b.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- msg:
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}
	return nil
}

func (b *MemoryBus) Subscribe(topic string) <-chan Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan Message, 100)
	// Deliver already published historical messages
	for _, m := range b.messages[topic] {
		ch <- m
	}
	b.subscribers[topic] = append(b.subscribers[topic], ch)
	return ch
}

func (b *MemoryBus) Consume(ctx context.Context, topic string, handler HandlerFunc) error {
	ch := b.Subscribe(topic)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			if err := handler(ctx, msg); err != nil {
				return err
			}
		}
	}
}

func (b *MemoryBus) GetMessages(topic string) []Message {
	b.mu.RLock()
	defer b.mu.RUnlock()
	msgs := b.messages[topic]
	out := make([]Message, len(msgs))
	copy(out, msgs)
	return out
}

func (b *MemoryBus) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for _, subs := range b.subscribers {
		for _, ch := range subs {
			close(ch)
		}
	}
	b.subscribers = make(map[string][]chan Message)
	return nil
}
