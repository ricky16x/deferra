package redisx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrRedisDown     = errors.New("redis: connection failed or service unavailable")
	ErrNonceReplayed = errors.New("redis: nonce already used")
	ErrRateLimited   = errors.New("redis: rate limit exceeded")
)

// Client defines the Redis operations used across Deferra services per Spec Section 5.2.
type Client interface {
	CheckAndSetNonce(ctx context.Context, merchant, nonce string, ttl time.Duration) (bool, error)
	IncrRateLimit(ctx context.Context, key string, ttl time.Duration) (int64, error)
	IncrVelocity(ctx context.Context, key string, ttl time.Duration) (int64, error)
	GetBureauCache(ctx context.Context, panHash string) ([]byte, error)
	SetBureauCache(ctx context.Context, panHash string, data []byte, ttl time.Duration) error
	GetIdempotency(ctx context.Context, operation, key string) ([]byte, error)
	SetIdempotency(ctx context.Context, operation, key string, data []byte, ttl time.Duration) error
	Ping(ctx context.Context) error
	FlushDB(ctx context.Context) error
	Close() error
}

// MemClient provides an in-memory thread-safe implementation of Client with expiration.
type MemClient struct {
	mu     sync.Mutex
	nonces map[string]time.Time
	counts map[string]int64
	cache  map[string]cacheItem
	idem   map[string]cacheItem
	isDown bool
}

type cacheItem struct {
	data      []byte
	expiresAt time.Time
}

func NewMemClient() *MemClient {
	return &MemClient{
		nonces: make(map[string]time.Time),
		counts: make(map[string]int64),
		cache:  make(map[string]cacheItem),
		idem:   make(map[string]cacheItem),
	}
}

func (m *MemClient) SetDown(down bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.isDown = down
}

func (m *MemClient) Ping(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return ErrRedisDown
	}
	return nil
}

func (m *MemClient) Close() error {
	return nil
}

func (m *MemClient) FlushDB(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return ErrRedisDown
	}
	m.nonces = make(map[string]time.Time)
	m.counts = make(map[string]int64)
	m.cache = make(map[string]cacheItem)
	m.idem = make(map[string]cacheItem)
	return nil
}

// CheckAndSetNonce checks if nonce exists for merchant. If not, records it and returns true.
// Fails closed if Redis is down per Spec Section 5.2.
func (m *MemClient) CheckAndSetNonce(_ context.Context, merchant, nonce string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return false, ErrRedisDown
	}

	key := fmt.Sprintf("nonce:%s:%s", merchant, nonce)
	now := time.Now().UTC()
	if exp, ok := m.nonces[key]; ok && now.Before(exp) {
		return false, nil // Replayed!
	}

	m.nonces[key] = now.Add(ttl)
	return true, nil
}

// IncrRateLimit increments rate limit counter. Fails closed if Redis is down.
func (m *MemClient) IncrRateLimit(_ context.Context, key string, _ time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return 0, ErrRedisDown
	}

	m.counts[key]++
	return m.counts[key], nil
}

// IncrVelocity increments sliding velocity counter.
func (m *MemClient) IncrVelocity(_ context.Context, key string, _ time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		// Fail conservative per Spec Section 5.2: return elevated counter
		return 999, nil
	}

	m.counts[key]++
	return m.counts[key], nil
}

// GetBureauCache gets cached report. Fails open on error (returns nil, nil).
func (m *MemClient) GetBureauCache(_ context.Context, panHash string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return nil, nil // Fail open per Spec Section 5.2
	}

	key := fmt.Sprintf("bureau:%s", panHash)
	item, ok := m.cache[key]
	if !ok || time.Now().UTC().After(item.expiresAt) {
		return nil, nil
	}
	res := make([]byte, len(item.data))
	copy(res, item.data)
	return res, nil
}

func (m *MemClient) SetBureauCache(_ context.Context, panHash string, data []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return nil // Fail open
	}

	key := fmt.Sprintf("bureau:%s", panHash)
	dCopy := make([]byte, len(data))
	copy(dCopy, data)
	m.cache[key] = cacheItem{
		data:      dCopy,
		expiresAt: time.Now().UTC().Add(ttl),
	}
	return nil
}

func (m *MemClient) GetIdempotency(_ context.Context, operation, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return nil, nil // Falls through to Postgres unique constraint
	}

	idemKey := fmt.Sprintf("idem:%s:%s", operation, key)
	item, ok := m.idem[idemKey]
	if !ok || time.Now().UTC().After(item.expiresAt) {
		return nil, nil
	}
	res := make([]byte, len(item.data))
	copy(res, item.data)
	return res, nil
}

func (m *MemClient) SetIdempotency(_ context.Context, operation, key string, data []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isDown {
		return nil
	}

	idemKey := fmt.Sprintf("idem:%s:%s", operation, key)
	dCopy := make([]byte, len(data))
	copy(dCopy, data)
	m.idem[idemKey] = cacheItem{
		data:      dCopy,
		expiresAt: time.Now().UTC().Add(ttl),
	}
	return nil
}

// RESPClient implements Client via direct standard library Redis RESP protocol (no external deps).
type RESPClient struct {
	addr     string
	password string
	timeout  time.Duration
	mu       sync.Mutex
	conn     net.Conn
	reader   *bufio.Reader
}

func NewRESPClient(addr string) *RESPClient {
	if addr == "" {
		addr = "localhost:6379"
	}
	return &RESPClient{
		addr:     addr,
		password: os.Getenv("REDIS_PASSWORD"),
		timeout:  2 * time.Second,
	}
}

func (c *RESPClient) dialLocked() error {
	conn, err := net.DialTimeout("tcp", c.addr, c.timeout)
	if err != nil {
		return err
	}
	c.conn = conn
	c.reader = bufio.NewReader(conn)
	if c.password != "" {
		if _, err := c.sendLocked("AUTH", c.password); err != nil {
			_ = conn.Close()
			c.conn = nil
			c.reader = nil
			return err
		}
	}
	return nil
}

func (c *RESPClient) sendLocked(args ...string) (any, error) {
	if err := c.conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return nil, err
	}
	var buf strings.Builder
	buf.WriteString(fmt.Sprintf("*%d\r\n", len(args)))
	for _, a := range args {
		buf.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(a), a))
	}
	if _, err := io.WriteString(c.conn, buf.String()); err != nil {
		return nil, err
	}
	return parseRESP(c.reader)
}

func (c *RESPClient) execute(args ...string) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		if err := c.dialLocked(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrRedisDown, err)
		}
	}

	res, err := c.sendLocked(args...)
	if err != nil {
		// Reconnect once on stale connection
		_ = c.conn.Close()
		c.conn = nil
		c.reader = nil
		if dialErr := c.dialLocked(); dialErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrRedisDown, dialErr)
		}
		res, err = c.sendLocked(args...)
		if err != nil {
			_ = c.conn.Close()
			c.conn = nil
			c.reader = nil
			return nil, fmt.Errorf("%w: %v", ErrRedisDown, err)
		}
	}
	return res, nil
}

func parseRESP(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) == 0 {
		return nil, errors.New("empty RESP line")
	}

	switch line[0] {
	case '+': // Simple string
		return line[1:], nil
	case '-': // Error
		return nil, errors.New(line[1:])
	case ':': // Integer
		return strconv.ParseInt(line[1:], 10, 64)
	case '$': // Bulk string
		length, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, err
		}
		if length == -1 {
			return nil, nil // Null bulk string
		}
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return string(buf[:length]), nil
	default:
		return line, nil
	}
}

func (c *RESPClient) Ping(_ context.Context) error {
	res, err := c.execute("PING")
	if err != nil {
		return err
	}
	if str, ok := res.(string); ok && strings.ToUpper(str) == "PONG" {
		return nil
	}
	return ErrRedisDown
}

func (c *RESPClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		err := c.conn.Close()
		c.conn = nil
		c.reader = nil
		return err
	}
	return nil
}

func (c *RESPClient) FlushDB(_ context.Context) error {
	_, err := c.execute("FLUSHDB")
	return err
}

func (c *RESPClient) CheckAndSetNonce(_ context.Context, merchant, nonce string, ttl time.Duration) (bool, error) {
	key := fmt.Sprintf("nonce:%s:%s", merchant, nonce)
	secs := int(ttl.Seconds())
	if secs < 1 {
		secs = 300
	}
	res, err := c.execute("SET", key, "1", "NX", "EX", strconv.Itoa(secs))
	if err != nil {
		return false, err // Fail-closed per Spec Section 5.2
	}
	if res == nil {
		return false, nil // Already exists (replayed)
	}
	return true, nil
}

const incrWithTTLScript = `
local c = redis.call('INCR', KEYS[1])
if c == 1 or redis.call('TTL', KEYS[1]) < 0 then
  redis.call('EXPIRE', KEYS[1], ARGV[1])
end
return c
`

func (c *RESPClient) IncrRateLimit(_ context.Context, key string, ttl time.Duration) (int64, error) {
	secs := int(ttl.Seconds())
	if secs < 1 {
		secs = 60
	}
	res, err := c.execute("EVAL", incrWithTTLScript, "1", key, strconv.Itoa(secs))
	if err != nil {
		return 0, err // Fail-closed per Spec Section 5.2
	}
	count, _ := res.(int64)
	return count, nil
}

func (c *RESPClient) IncrVelocity(_ context.Context, key string, ttl time.Duration) (int64, error) {
	secs := int(ttl.Seconds())
	if secs < 1 {
		secs = 3600
	}
	res, err := c.execute("EVAL", incrWithTTLScript, "1", key, strconv.Itoa(secs))
	if err != nil {
		// Fail conservative per Spec Section 5.2: treat as high velocity and surface error
		return 999, err
	}
	count, _ := res.(int64)
	return count, nil
}

func (c *RESPClient) GetBureauCache(_ context.Context, panHash string) ([]byte, error) {
	key := fmt.Sprintf("bureau:%s", panHash)
	res, err := c.execute("GET", key)
	if err != nil {
		return nil, nil // Fail open per Spec Section 5.2
	}
	if str, ok := res.(string); ok {
		return []byte(str), nil
	}
	return nil, nil
}

func (c *RESPClient) SetBureauCache(_ context.Context, panHash string, data []byte, ttl time.Duration) error {
	key := fmt.Sprintf("bureau:%s", panHash)
	secs := int(ttl.Seconds())
	if secs < 1 {
		secs = 86400
	}
	_, err := c.execute("SET", key, string(data), "EX", strconv.Itoa(secs))
	return err
}

func (c *RESPClient) GetIdempotency(_ context.Context, operation, key string) ([]byte, error) {
	idemKey := fmt.Sprintf("idem:%s:%s", operation, key)
	res, err := c.execute("GET", idemKey)
	if err != nil {
		return nil, nil // Fall through to Postgres constraint
	}
	if str, ok := res.(string); ok {
		return []byte(str), nil
	}
	return nil, nil
}

func (c *RESPClient) SetIdempotency(_ context.Context, operation, key string, data []byte, ttl time.Duration) error {
	idemKey := fmt.Sprintf("idem:%s:%s", operation, key)
	secs := int(ttl.Seconds())
	if secs < 1 {
		secs = 3600
	}
	_, err := c.execute("SET", idemKey, string(data), "EX", strconv.Itoa(secs))
	return err
}
