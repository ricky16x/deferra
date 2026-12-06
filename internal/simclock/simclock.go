package simclock

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ClockInfo describes the current state of the simulated clock per Spec Section 9.1.
type ClockInfo struct {
	BaseReal   time.Time `json:"base_real_ts"`
	BaseSim    time.Time `json:"base_sim_ts"`
	CurrentSim time.Time `json:"current_sim_ts"`
	Speed      int       `json:"speed"`
	Paused     bool      `json:"paused"`
}

// Clock provides current simulated or real time and controls per Spec Section 9.1.
type Clock interface {
	Now(ctx context.Context) time.Time
	GetInfo(ctx context.Context) (ClockInfo, error)
	SetSpeed(ctx context.Context, speed int) error
	SetPaused(ctx context.Context, paused bool) error
	Advance(ctx context.Context, d time.Duration) error
}

// FixedClock is a deterministic clock for unit and property tests.
type FixedClock struct {
	mu     sync.RWMutex
	now    time.Time
	speed  int
	paused bool
}

func NewFixedClock(t time.Time) *FixedClock {
	return &FixedClock{now: t, speed: 1, paused: false}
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

func (f *FixedClock) Advance(_ context.Context, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	return nil
}

func (f *FixedClock) SetSpeed(_ context.Context, speed int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if speed < 0 {
		return fmt.Errorf("simclock: speed must be non-negative, got %d", speed)
	}
	f.speed = speed
	return nil
}

func (f *FixedClock) SetPaused(_ context.Context, paused bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = paused
	return nil
}

func (f *FixedClock) GetInfo(_ context.Context) (ClockInfo, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return ClockInfo{
		BaseReal:   f.now,
		BaseSim:    f.now,
		CurrentSim: f.now,
		Speed:      f.speed,
		Paused:     f.paused,
	}, nil
}

// DBClock reads and controls simulated clock configuration in the sim_clock table in lending_db.
type DBClock struct {
	mu   sync.Mutex
	pool *pgxpool.Pool
}

func NewDBClock(pool *pgxpool.Pool) *DBClock {
	return &DBClock{pool: pool}
}

func (c *DBClock) Now(ctx context.Context) time.Time {
	if c.pool == nil {
		return time.Now().UTC()
	}

	info, err := c.GetInfo(ctx)
	if err != nil {
		return time.Now().UTC()
	}
	return info.CurrentSim
}

func (c *DBClock) GetInfo(ctx context.Context) (ClockInfo, error) {
	if c.pool == nil {
		now := time.Now().UTC()
		return ClockInfo{BaseReal: now, BaseSim: now, CurrentSim: now, Speed: 1, Paused: false}, nil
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
		now := time.Now().UTC()
		return ClockInfo{BaseReal: now, BaseSim: now, CurrentSim: now, Speed: 1, Paused: false}, err
	}

	currentSim := baseSim.UTC()
	if !paused {
		realNow := time.Now().UTC()
		elapsedReal := realNow.Sub(baseReal)
		elapsedSim := time.Duration(int64(elapsedReal) * int64(speed))
		currentSim = baseSim.Add(elapsedSim).UTC()
	}

	return ClockInfo{
		BaseReal:   baseReal.UTC(),
		BaseSim:    baseSim.UTC(),
		CurrentSim: currentSim,
		Speed:      speed,
		Paused:     paused,
	}, nil
}

// SetSpeed re-bases the sim_clock row before changing speed so simulated time never jumps.
func (c *DBClock) SetSpeed(ctx context.Context, speed int) error {
	if speed < 0 {
		return fmt.Errorf("simclock: speed must be non-negative, got %d", speed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	info, err := c.GetInfo(ctx)
	if err != nil {
		return err
	}

	nowReal := time.Now().UTC()
	nowSim := info.CurrentSim

	_, err = c.pool.Exec(ctx, `
		UPDATE sim_clock
		SET base_real_ts = $1, base_sim_ts = $2, speed = $3, updated_at = NOW()
		WHERE id = 1
	`, nowReal, nowSim, speed)
	return err
}

// SetPaused freezes or resumes the clock by re-basing to nowSim.
func (c *DBClock) SetPaused(ctx context.Context, paused bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	info, err := c.GetInfo(ctx)
	if err != nil {
		return err
	}

	nowReal := time.Now().UTC()
	nowSim := info.CurrentSim

	_, err = c.pool.Exec(ctx, `
		UPDATE sim_clock
		SET base_real_ts = $1, base_sim_ts = $2, paused = $3, updated_at = NOW()
		WHERE id = 1
	`, nowReal, nowSim, paused)
	return err
}

// Advance shifts simulated time by duration d (e.g. 7d, 30d).
func (c *DBClock) Advance(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	info, err := c.GetInfo(ctx)
	if err != nil {
		return err
	}

	nowReal := time.Now().UTC()
	newSim := info.CurrentSim.Add(d)

	_, err = c.pool.Exec(ctx, `
		UPDATE sim_clock
		SET base_real_ts = $1, base_sim_ts = $2, updated_at = NOW()
		WHERE id = 1
	`, nowReal, newSim)
	return err
}
