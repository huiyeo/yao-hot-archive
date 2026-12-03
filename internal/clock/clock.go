package clock

import (
	"sync"
	"time"
	_ "time/tzdata"
)

// ShanghaiLocation is the global business timezone (UTC+8, Asia/Shanghai).
var ShanghaiLocation = loadShanghai()

func loadShanghai() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

// Clock is the single time seam for the entire application.
type Clock interface {
	Now() time.Time
}

// RealClock returns the current system time in Asia/Shanghai.
type RealClock struct{}

// Now returns the current wall clock time in Asia/Shanghai.
func (RealClock) Now() time.Time {
	return time.Now().In(ShanghaiLocation)
}

// FakeClock is a thread-safe controllable clock for deterministic testing.
type FakeClock struct {
	mu  sync.RWMutex
	now time.Time
}

// NewFake creates a FakeClock initialized to the given time in Asia/Shanghai.
func NewFake(initial time.Time) *FakeClock {
	return &FakeClock{now: initial.In(ShanghaiLocation)}
}

// Now returns the current simulated time in Asia/Shanghai.
func (c *FakeClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Set replaces the simulated time.
func (c *FakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.In(ShanghaiLocation)
}

// Advance moves the simulated clock forward by d.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}
