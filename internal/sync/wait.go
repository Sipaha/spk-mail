package sync

import (
	"context"
	"time"
)

const (
	defaultWakeCheckInterval = 5 * time.Second
	defaultWallJumpThreshold = 15 * time.Second
)

// waitClock lets tests inject controlled wall-clock readings and timers into
// waitWithWakeDetection without sleeping in real time.
type waitClock struct {
	now           func() time.Time
	newTimer      func(d time.Duration) (<-chan time.Time, func())
	checkInterval time.Duration
	jumpThreshold time.Duration
}

// waitWithWakeDetection sleeps for up to d while watching wall-clock jumps
// (using Round(0)/UnixNano instead of monotonic time.Sub, because Linux
// CLOCK_MONOTONIC pauses during system suspend). When d > checkInterval (5s),
// it wakes periodically every checkInterval to probe the wall clock; if the
// wall clock advances by more than jumpThreshold (15s) beyond the expected step,
// it returns woke=true immediately so callers can reset backoff and reconnect.
func waitWithWakeDetection(ctx context.Context, d time.Duration, clk *waitClock) (woke bool, cancelled bool) {
	if ctx.Err() != nil {
		return false, true
	}
	if d <= 0 {
		return false, false
	}

	nowFn := time.Now
	newTimer := func(dur time.Duration) (<-chan time.Time, func()) {
		t := time.NewTimer(dur)
		return t.C, func() { t.Stop() }
	}
	checkInterval := defaultWakeCheckInterval
	jumpThreshold := defaultWallJumpThreshold

	if clk != nil {
		if clk.now != nil {
			nowFn = clk.now
		}
		if clk.newTimer != nil {
			newTimer = clk.newTimer
		}
		if clk.checkInterval > 0 {
			checkInterval = clk.checkInterval
		}
		if clk.jumpThreshold > 0 {
			jumpThreshold = clk.jumpThreshold
		}
	}

	wallNanos := func() int64 {
		return nowFn().Round(0).UnixNano()
	}

	remaining := d
	prevWall := wallNanos()

	for remaining > 0 {
		step := remaining
		if d > checkInterval && step > checkInterval {
			step = checkInterval
		}
		ch, stop := newTimer(step)
		select {
		case <-ctx.Done():
			stop()
			return false, true
		case <-ch:
			stop()
		}
		curWall := wallNanos()
		wallDelta := time.Duration(curWall - prevWall)
		if wallDelta > step+jumpThreshold {
			return true, false
		}
		prevWall = curWall
		remaining -= step
	}
	return false, false
}
