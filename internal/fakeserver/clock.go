//go:build !wasip1

package fakeserver

import (
	"sync"
	"time"
)

// offsetClock is the base clock plus an offset the control API can advance,
// so a harness reaches accept_by / token expiry without waiting.
type offsetClock struct {
	base func() time.Time
	mu   sync.Mutex
	off  time.Duration
}

func newOffsetClock(base func() time.Time) *offsetClock {
	if base == nil {
		base = time.Now
	}
	return &offsetClock{base: base}
}

func (c *offsetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.base().UTC().Add(c.off)
}

func (c *offsetClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}
