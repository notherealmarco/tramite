package fetch

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestBusOneSocket(t *testing.T) {
	var (
		mu       sync.Mutex
		client   string
		sessions int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		client = r.Header.Get("X-BusOne-Client")
		sessions++
		first := sessions == 1
		mu.Unlock()
		ctx := r.Context()
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"vehicle_positions","timestamp":100,"count":4,"url":"/x/gtfs-rt/vehicle-positions.pb"}`))
		c.Write(ctx, websocket.MessageText, []byte(`not json`))
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"trip_updates","timestamp":101}`))
		if first {
			c.Close(websocket.StatusGoingAway, "restart") // the client must reconnect
			return
		}
		c.Read(ctx) // until the client leaves
	}))
	defer srv.Close()

	type notice struct {
		feed string
		ts   int64
	}
	notices := make(chan notice, 10)
	states := make(chan bool, 10)
	ctx, cancel := context.WithCancel(context.Background())
	b := &BusOneSocket{URL: "ws" + strings.TrimPrefix(srv.URL, "http"),
		Headers:    map[string]string{"X-BusOne-Client": "test"},
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnNotice:   func(f string, ts int64) { notices <- notice{f, ts} },
		OnState:    func(up bool) { states <- up },
		MinBackoff: 10 * time.Millisecond}
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()

	want := []notice{{"vehicle_positions", 100}, {"trip_updates", 101}, {"vehicle_positions", 100}, {"trip_updates", 101}}
	for i, w := range want {
		select {
		case n := <-notices:
			if n != w {
				t.Fatalf("notice %d: %+v, want %+v", i, n, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("notice %d never came", i)
		}
	}
	cancel()
	<-done
	var got []bool
	for len(states) > 0 {
		got = append(got, <-states)
	}
	if len(got) != 4 || !got[0] || got[1] || !got[2] || got[3] {
		t.Fatalf("states %v, want up, down, up, down", got)
	}
	if client != "test" {
		t.Fatalf("identification header not sent: %q", client)
	}
}
