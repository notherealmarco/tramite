package service

import (
	"context"
	"testing"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/fetch"
)

func testControl(rt config.RealtimeFeed) (*control, *waiter) {
	src := engine.NewSource(config.Source{ID: "x", Realtime: rt}, "")
	c := newControl(src, time.Now())
	p := &fetch.Poller{MinPoll: rt.MinPoll.Duration, FastPoll: time.Second}
	return c, &waiter{c: c, feed: "trip_updates", p: p, lastFetch: time.Now()}
}

func d(x time.Duration) config.Duration { return config.Duration{Duration: x} }

func next(t *testing.T, w *waiter, within time.Duration) (string, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	t0 := time.Now()
	tr, ok := w.next(ctx)
	if !ok {
		t.Fatalf("no fetch within %s", within)
	}
	return tr, time.Since(t0)
}

func TestNoticesRespectMinPoll(t *testing.T) {
	c, w := testControl(config.RealtimeFeed{MinPoll: d(300 * time.Millisecond)})
	c.setSocket(true)
	// Announced right after a fetch: wait out min_poll, then fetch.
	c.notice("trip_updates", 10)
	tr, took := next(t, w, 2*time.Second)
	if tr != triggerNotice || took < 250*time.Millisecond {
		t.Fatalf("got %s after %s, want notice after ~300ms", tr, took)
	}
	w.lastFetch = time.Now().Add(-time.Second)
	// A version already fetched is not fetched again; a newer one is, at once.
	c.notice("trip_updates", 10)
	go func() { time.Sleep(50 * time.Millisecond); c.notice("trip_updates", 11) }()
	tr, took = next(t, w, 2*time.Second)
	if tr != triggerNotice || took < 40*time.Millisecond || took > 250*time.Millisecond {
		t.Fatalf("got %s after %s, want the newer notice at once", tr, took)
	}
	// Socket down: polling takes over (min_poll, the upstream has no 304).
	w.lastFetch = time.Now()
	go func() { time.Sleep(50 * time.Millisecond); c.setSocket(false) }()
	tr, took = next(t, w, 2*time.Second)
	if tr != triggerPoll || took < 250*time.Millisecond {
		t.Fatalf("got %s after %s, want a poll after min_poll", tr, took)
	}
}

func TestIdleAndWake(t *testing.T) {
	c, w := testControl(config.RealtimeFeed{MinPoll: d(50 * time.Millisecond),
		IdlePoll: d(time.Hour), IdleAfter: d(time.Minute)})
	if c.isIdle(time.Now()) {
		t.Fatal("idle right after start")
	}
	c.lastUse.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	if !c.isIdle(time.Now()) {
		t.Fatal("not idle after idle_after without requests")
	}
	// Idling: no fetch for an hour, until someone asks.
	go func() { time.Sleep(50 * time.Millisecond); c.touch(time.Now()) }()
	tr, took := next(t, w, 2*time.Second)
	if tr != triggerWake || took > time.Second {
		t.Fatalf("got %s after %s, want wake at once", tr, took)
	}
	// Awake: plain polling, and a request doesn't trigger extra fetches.
	w.lastFetch = time.Now()
	c.touch(time.Now())
	if tr, _ = next(t, w, 2*time.Second); tr != triggerPoll {
		t.Fatalf("got %s, want poll", tr)
	}
}

func TestIdleOffByDefault(t *testing.T) {
	c, _ := testControl(config.RealtimeFeed{MinPoll: d(time.Second)})
	c.lastUse.Store(0)
	if c.isIdle(time.Now()) {
		t.Fatal("idles without idle_poll")
	}
}
