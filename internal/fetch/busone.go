package fetch

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// BusOneSocket follows BusOne's WebSocket for one namespace
// (wss://proxy.busone.app/<ns>/ws), which announces each new version of
// the namespace's realtime feeds:
//
//	{"type":"trip_updates","timestamp":1783121577,"count":58,"url":"/<ns>/gtfs-rt/trip-updates.pb"}
//
// It sends the latest one right after connecting. The url field is ignored:
// the feeds are fetched from the configured URLs.
type BusOneSocket struct {
	URL     string
	Headers map[string]string
	Client  *http.Client
	Log     *slog.Logger
	// OnNotice gets the feed ("trip_updates", "vehicle_positions") and the
	// announced version's timestamp (Unix seconds).
	OnNotice func(feed string, timestamp int64)
	// OnState is told when the socket comes up (true) or goes down (false).
	OnState func(up bool)

	// PingEvery checks that a quiet socket (no service at night) is alive.
	PingEvery time.Duration
	// Backoff bounds between reconnection attempts.
	MinBackoff, MaxBackoff time.Duration
}

type busOneNotice struct {
	Type      string `json:"type"`
	Timestamp int64  `json:"timestamp"`
}

// Run keeps the socket open until ctx ends, reconnecting with backoff.
func (b *BusOneSocket) Run(ctx context.Context) {
	ping, minB, maxB := b.PingEvery, b.MinBackoff, b.MaxBackoff
	if ping == 0 {
		ping = 30 * time.Second
	}
	if minB == 0 {
		minB = 2 * time.Second
	}
	if maxB == 0 {
		maxB = 5 * time.Minute
	}
	backoff := minB
	for {
		start := time.Now()
		err := b.session(ctx, ping)
		if ctx.Err() != nil {
			return
		}
		// A session that lasted a while was healthy: start over gently.
		if time.Since(start) > maxB {
			backoff = minB
		}
		b.Log.Warn("BusOne socket closed, reconnecting", "url", b.URL, "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, maxB)
	}
}

// session is one connection: read notices until it fails.
func (b *BusOneSocket) session(ctx context.Context, ping time.Duration) error {
	h := http.Header{}
	for k, v := range b.Headers {
		h.Set(k, v)
	}
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	c, _, err := websocket.Dial(dctx, b.URL, &websocket.DialOptions{HTTPClient: b.Client, HTTPHeader: h})
	cancel()
	if err != nil {
		return err
	}
	defer c.CloseNow()
	b.OnState(true)
	defer b.OnState(false)
	b.Log.Info("BusOne socket open", "url", b.URL)

	sctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		t := time.NewTicker(ping)
		defer t.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(sctx, 15*time.Second)
				err := c.Ping(pctx)
				cancel()
				if err != nil {
					c.CloseNow() // ends the read below
					return
				}
			}
		}
	}()
	for {
		_, msg, err := c.Read(sctx)
		if err != nil {
			return err
		}
		var n busOneNotice
		if err := json.Unmarshal(msg, &n); err != nil {
			b.Log.Warn("BusOne socket: bad message", "url", b.URL, "err", err)
			continue
		}
		switch n.Type {
		case "trip_updates", "vehicle_positions":
			b.OnNotice(n.Type, n.Timestamp)
		}
	}
}
