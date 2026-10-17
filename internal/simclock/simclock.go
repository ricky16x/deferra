package simclock

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Clock provides current simulated or real time per Spec Section 9.1.
type Clock interface {
	Now(ctx context.Context) time.Time
}

// FixedClock is a simple deterministic clock for unit tests.
type FixedClock struct {
	mu  sync.RWMutex
	now time.Time
}

func NewFixedClock(t time.Time) *FixedClock {
	return &FixedClock{now: t}
}

func (f *FixedClock) Now(_ context.Context) time.Time {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.now
}

func (f *FixedClock) Set(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = t
}

func (f *FixedClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// DBClock reads simulated clock configuration from the sim_clock table in lending_db.
type DBClock struct {
	pool *pgxpool.Pool
}

func NewDBClock(pool *pgxpool.Pool) *DBClock {
	return &DBClock{pool: pool}
}

func (c *DBClock) Now(ctx context.Context) time.Time {
	if c.pool == nil {
		return time.Now().UTC()
	}

	row := c.pool.QueryRow(ctx, `
		SELECT base_real_ts, base_sim_ts, speed, paused
		FROM sim_clock
		WHERE id = 1
	`)

	var baseReal, baseSim time.Time
	var speed int
	var paused bool

	if err := row.Scan(&baseReal, &baseSim, &speed, &paused); err != nil {
		return time.Now().UTC()
	}

	if paused {
		return baseSim.UTC()
	}

	realNow := time.Now().UTC()
	elapsedReal := realNow.Sub(baseReal)
	elapsedSim := time.Duration(int64(elapsedReal) * int64(speed))
	return baseSim.Add(elapsedSim).UTC()
}
