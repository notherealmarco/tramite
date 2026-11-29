package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/fetch"
	"git.marcorealacci.me/marcorealacci/tramite/internal/metrics"
)

// socketFallback: with BusOne's socket up, a feed with no announcement for
// this long is fetched anyway (a quiet socket that is no longer delivering).
const socketFallback = 5 * time.Minute

// control decides when one source's realtime feeds are fetched: BusOne's
// announcements (busone_ws), polling, and idling while nobody asks.
type control struct {
	src *engine.Source

	lastUse atomic.Int64 // UnixNano of the last request about the source
	idle    atomic.Bool  // as last reported (metric, wake on change)
	wsUp    atomic.Bool

	mu   sync.Mutex
	feed map[string]*feedSignals
}

// feedSignals wake one feed's fetch loop. Each holds at most one pending
// signal; a newer one replaces nothing (the loop reads the latest state).
type feedSignals struct {
	notice  chan int64    // BusOne announced a version (its timestamp)
	wake    chan struct{} // the source woke from idling
	changed chan struct{} // the socket came up or went down
}

func newControl(src *engine.Source, now time.Time) *control {
	c := &control{src: src, feed: map[string]*feedSignals{}}
	c.lastUse.Store(now.UnixNano()) // just started: not idle yet
	for _, f := range []string{"vehicle_positions", "trip_updates", "alerts"} {
		c.feed[f] = &feedSignals{notice: make(chan int64, 1), wake: make(chan struct{}, 1),
			changed: make(chan struct{}, 1)}
	}
	return c
}

func signal[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}

// replace puts v in a one-slot channel, dropping an older value.
func replace[T any](ch chan T, v T) {
	for {
		select {
		case ch <- v:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// isIdle: idling is on and nobody asked about the source for IdleAfter.
func (c *control) isIdle(now time.Time) bool {
	rt := c.src.Cfg.Realtime
	if rt.IdlePoll.Duration <= 0 {
		return false
	}
	return now.Sub(time.Unix(0, c.lastUse.Load())) > rt.IdleAfter.Duration
}

// touch records a request about the source; an idling source wakes up and
// fetches right away.
func (c *control) touch(now time.Time) {
	wasIdle := c.isIdle(now)
	c.lastUse.Store(now.UnixNano())
	if wasIdle {
		for _, f := range c.feed {
			signal(f.wake, struct{}{})
		}
	}
	c.reportIdle(false)
}

func (c *control) reportIdle(idle bool) {
	if c.idle.Swap(idle) != idle {
		metrics.Idle.WithLabelValues(c.src.Cfg.ID).Set(b2f(idle))
	}
}

func (c *control) setSocket(up bool) {
	c.wsUp.Store(up)
	metrics.BusOneSocket.WithLabelValues(c.src.Cfg.ID).Set(b2f(up))
	for _, f := range c.feed {
		signal(f.changed, struct{}{})
	}
}

func (c *control) notice(feed string, ts int64) {
	if f := c.feed[feed]; f != nil {
		replace(f.notice, ts)
	}
}

// Fetch triggers, for the metric.
const (
	triggerPoll   = "poll"
	triggerNotice = "notice"
	triggerIdle   = "idle"
	triggerWake   = "wake"
	triggerQuiet  = "socket_quiet"
)

// waiter is one feed's schedule between fetches.
type waiter struct {
	c          *control
	feed       string
	p          *fetch.Poller
	lastFetch  time.Time
	lastNotice int64 // timestamp of the newest announcement fetched
}

// next waits until the feed should be fetched again and says why; false
// when ctx ended.
func (w *waiter) next(ctx context.Context) (string, bool) {
	rt := w.c.src.Cfg.Realtime
	sig := w.c.feed[w.feed]
	for {
		now := time.Now()
		idle := w.c.isIdle(now)
		w.c.reportIdle(idle)
		var delay time.Duration
		var notices chan int64
		trigger := triggerPoll
		switch {
		case idle:
			delay, trigger = rt.IdlePoll.Duration-now.Sub(w.lastFetch), triggerIdle
		case w.c.wsUp.Load() && w.feed != "alerts":
			delay, trigger = socketFallback-now.Sub(w.lastFetch), triggerQuiet
			notices = sig.notice
		default:
			delay = w.p.NextDelay(now)
		}
		if delay <= 0 {
			return trigger, true
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", false
		case <-t.C:
			if idle && !w.c.isIdle(time.Now()) {
				return triggerWake, true // woke while waiting
			}
			return trigger, true
		case <-sig.wake:
			t.Stop()
			if !idle {
				continue // stale signal: we were not idling
			}
			return triggerWake, true
		case <-sig.changed:
			t.Stop()
			continue
		case ts := <-notices:
			t.Stop()
			if ts != 0 && ts <= w.lastNotice {
				continue // that version was already fetched
			}
			// Never more often than min_poll: later announcements during
			// the wait are covered by this fetch.
			if d := rt.MinPoll.Duration - time.Since(w.lastFetch); d > 0 {
				select {
				case <-ctx.Done():
					return "", false
				case <-time.After(d):
				}
			}
			w.lastNotice = ts
			select { // the version announced during the wait is in this fetch
			case n := <-sig.notice:
				w.lastNotice = max(w.lastNotice, n)
			default:
			}
			return triggerNotice, true
		}
	}
}
