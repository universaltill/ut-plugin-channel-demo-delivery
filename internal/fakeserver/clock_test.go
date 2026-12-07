//go:build !wasip1

package fakeserver

import (
	"testing"
	"time"
)

func TestOffsetClockAdvanceMovesNow(t *testing.T) {
	base := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC) // fixed-date:ok injected base clock
	c := newOffsetClock(func() time.Time { return base })
	if !c.Now().Equal(base) {
		t.Fatal("Now must start at the base clock")
	}
	c.Advance(300 * time.Second)
	if got := c.Now(); !got.Equal(base.Add(300 * time.Second)) {
		t.Fatalf("Now after Advance = %v", got)
	}
	base = base.Add(time.Minute)
	if got := c.Now(); !got.Equal(base.Add(300 * time.Second)) {
		t.Fatal("the base clock keeps running underneath the offset")
	}
}
