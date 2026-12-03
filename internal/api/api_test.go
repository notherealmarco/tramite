package api_test

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/api"
	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	g "git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
	"git.marcorealacci.me/marcorealacci/tramite/internal/service"
)

func setup(t *testing.T) (*httptest.Server, *engine.Source, *service.Service) {
	t.Helper()
	cfg, err := config.Parse([]byte(`sources: [{id: rome, static: {url: x}}]`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	svc := service.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	src := svc.Source("rome")
	now := g.At(14, 30, 0)
	src.Now = func() time.Time { return now }
	f, err := gtfs.Load(g.Zip(g.Line60), nil, "v1")
	if err != nil {
		t.Fatal(err)
	}
	src.SetStatic(f)
	srv := httptest.NewServer((&api.API{Svc: svc}).Handler())
	t.Cleanup(srv.Close)
	return srv, src, svc
}

func TestDeparturesEndpointAndETag(t *testing.T) {
	srv, _, _ := setup(t)
	resp, err := http.Get(srv.URL + "/v1/stops/rome_A/departures?n=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b engine.Board
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || len(b.StopTimes) != 2 || b.StopTimes[0].GTFSTripID != "out1" {
		t.Fatalf("status %d board %+v", resp.StatusCode, b)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/v1/stops/rome_A/departures?n=2", nil)
	req.Header.Set("If-None-Match", resp.Header.Get("ETag"))
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusNotModified {
		t.Fatalf("want 304, got %d", r2.StatusCode)
	}
	for path, want := range map[string]int{
		"/v1/stops/nope_A/departures":           404,
		"/v1/stops/rome_ZZ/departures":          404,
		"/v1/stops/rome_A/departures?n=0":       400,
		"/v1/stops/rome_A/departures?trip=nope": 404,
		// A trip id of another timetable version, matched by run.
		"/v1/stops/rome_A/departures?trip=20261113_14:33_rome_old&line=rome_60": 200,
		"/v1/stops/rome_A/departures?trip=20261113_14:33_rome_old&line=rome_61": 404,
		"/v1/vehicles?bbox=1,2,3": 400,
		"/readyz":                 200,
		"/metrics":                200,
	} {
		r, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != want {
			t.Errorf("%s: got %d want %d", path, r.StatusCode, want)
		}
	}
}

// The stream sends the current state on connect, then again when it changes.
func TestStream(t *testing.T) {
	srv, src, svc := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/stream?line=rome_60", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	sc := bufio.NewScanner(resp.Body)
	next := func() string {
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				return d
			}
		}
		t.Fatal("stream ended")
		return ""
	}
	if d := next(); !strings.Contains(d, `"id":`) {
		t.Fatalf("hello first: %s", d)
	}
	if d := next(); !strings.Contains(d, `"topic":"line=rome_60"`) || !strings.Contains(d, `"data":[]`) {
		t.Fatalf("first event: %s", d)
	}
	// A bus appears on line 60: pushed.
	ts, vs, _ := live.ParseVehicles(g.Vehicles(g.At(14, 30, 0), g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 1, Lat: 41.9, Lon: 12.5}))
	src.ApplyVehicles(ts, vs)
	svc.Notify("rome")
	if d := next(); !strings.Contains(d, `"id":"5039"`) {
		t.Fatalf("second event: %s", d)
	}
}

// Pub/sub: one stream, topics added and removed with POST.
func TestStreamTopics(t *testing.T) {
	srv, src, svc := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	next := func() (string, string) {
		var ev string
		for sc.Scan() {
			if e, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				ev = e
			}
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				return ev, d
			}
		}
		t.Fatal("stream ended")
		return "", ""
	}
	ev, d := next()
	var hello struct{ ID string }
	if json.Unmarshal([]byte(d), &hello); ev != "hello" || len(hello.ID) != 32 {
		t.Fatalf("hello: %s %s", ev, d)
	}
	post := func(body string) int {
		r, err := http.Post(srv.URL+"/v1/stream/"+hello.ID+"/topics", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if c := post(`{"add":["line=rome_60","departures=rome_A,trip=20261113_14:33_rome_out1","trip=20261113_14:49_rome_out2,stop=rome_B"]}`); c != 204 {
		t.Fatalf("add: %d", c)
	}
	got := map[string]string{}
	for range 3 {
		ev, d := next()
		var e struct{ Topic string }
		json.Unmarshal([]byte(d), &e)
		got[e.Topic] = ev
	}
	if got["line=rome_60"] != "vehicles" || got["departures=rome_A,trip=20261113_14:33_rome_out1"] != "departures" ||
		got["trip=20261113_14:49_rome_out2,stop=rome_B"] != "trip" {
		t.Fatalf("current state on subscribe: %v", got)
	}
	// Unsubscribe the line: a new bus on it is not pushed; the trip still is.
	if c := post(`{"remove":["line=rome_60"]}`); c != 204 {
		t.Fatalf("remove: %d", c)
	}
	ts, vs, _ := live.ParseVehicles(g.Vehicles(g.At(14, 30, 0), g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 1, Lat: 41.9, Lon: 12.5}))
	src.ApplyVehicles(ts, vs)
	svc.Notify("rome")
	if _, d := next(); !strings.Contains(d, `"topic":"departures=rome_A,trip=`) || !strings.Contains(d, `"id":"5039"`) {
		t.Fatalf("after change: %s", d)
	}
	for body, want := range map[string]int{
		`{"add":["nope=1"]}`:                         400,
		`{"add":["trip=zz_1"]}`:                      400,
		`{"add":["trip=rome_1,x=1"]}`:                400,
		`{"add":["departures=zz_A"]}`:                400,
		`{"add":["departures=rome_A,window=soon"]}`:  400,
		`{"add":["departures=rome_A,3,window=25h"]}`: 400,
		`not json`: 400,
	} {
		if c := post(body); c != want {
			t.Errorf("%s: got %d want %d", body, c, want)
		}
	}
	r, _ := http.Post(srv.URL+"/v1/stream/deadbeef/topics", "application/json", strings.NewReader(`{}`))
	r.Body.Close()
	if r.StatusCode != 404 {
		t.Fatalf("unknown stream: %d", r.StatusCode)
	}
}

// The departures topic takes window= as the GET endpoint does, in any order
// with n; without it the default window. A bad window is refused.
func TestStreamDeparturesWindow(t *testing.T) {
	srv, _, _ := setup(t)
	// 14:30: out1 reaches C at 14:50, out2 at 15:06, out3 at 15:22; at A
	// out1 leaves at 14:33, in2 arrives at 14:40, out2 leaves at 14:49.
	want := map[string][]string{
		"departures=rome_C,window=25m":   {"out1"},
		"departures=rome_C":              {"out1", "out2", "out3"},
		"departures=rome_A,3,window=15m": {"out1", "in2"},
		"departures=rome_A,window=15m,3": {"out1", "in2"},
		"departures=rome_A,3":            {"out1", "in2", "out2"},
	}
	q := url.Values{}
	for name := range want {
		stop, _ := strings.CutPrefix(name, "departures=")
		q.Add("departures", stop)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/stream?"+q.Encode(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := map[string][]string{}
	sc := bufio.NewScanner(resp.Body)
	for len(got) < len(want) && sc.Scan() {
		d, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var e struct {
			Topic string
			Data  *engine.Board
		}
		if json.Unmarshal([]byte(d), &e); e.Data == nil {
			continue // hello
		}
		ids := []string{}
		for _, st := range e.Data.StopTimes {
			ids = append(ids, st.GTFSTripID)
		}
		got[e.Topic] = ids
	}
	for name, ids := range want {
		if !slices.Equal(got[name], ids) {
			t.Errorf("%s: %v, want %v", name, got[name], ids)
		}
	}
	for _, w := range []string{"soon", "0s", "-5m", "25h"} {
		r, err := http.Get(srv.URL + "/v1/stream?" + url.Values{"departures": {"rome_A,window=" + w}}.Encode())
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Errorf("window=%s: got %d, want 400", w, r.StatusCode)
		}
	}
}

// Where a trip ends nothing leaves: its row is the arrival, with no
// departure fields in the JSON; a departure's row keeps all four times.
func TestArrivalRowJSON(t *testing.T) {
	srv, _, _ := setup(t)
	resp, err := http.Get(srv.URL + "/v1/stops/rome_A/departures")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b struct{ StopTimes []map[string]json.RawMessage }
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		t.Fatal(err)
	}
	rows := map[string]map[string]json.RawMessage{}
	for _, r := range b.StopTimes {
		var id string
		json.Unmarshal(r["gtfsTripId"], &id)
		rows[id] = r
	}
	in2, out1 := rows["in2"], rows["out1"]
	if in2 == nil || out1 == nil {
		t.Fatalf("want out1 leaving A and in2 ending there: %v", rows)
	}
	for _, k := range []string{"departure", "scheduledDeparture"} {
		if _, ok := in2[k]; ok {
			t.Errorf("in2 ends at A: %s in its row", k)
		}
		if _, ok := out1[k]; !ok {
			t.Errorf("out1 leaves A: no %s in its row", k)
		}
	}
	for k, v := range map[string]string{
		"arrival":                  `"2026-11-13T13:40:00Z"`,
		"scheduledArrival":         `"2026-11-13T13:40:00Z"`,
		"realTime":                 `false`,
		"departureTimestampReason": `"NO_RT_DATA"`,
		"stopSequence":             `3`,
	} {
		if string(in2[k]) != v {
			t.Errorf("in2 at A: %s %s, want %s", k, in2[k], v)
		}
	}
}

func TestAreaVehiclesTripRowAndGzip(t *testing.T) {
	srv, src, _ := setup(t)
	src.Cfg.Quirks.Inference.Enabled = true
	ts, vs, _ := live.ParseVehicles(g.Vehicles(g.At(14, 30, 0),
		g.VP{Label: "3429", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Lat: 41.905, Lon: 12.505}))
	src.ApplyVehicles(ts, vs)

	req, _ := http.NewRequest("GET", srv.URL+"/v1/vehicles?bbox=41.8,12.4,42.0,12.6", nil)
	req.Header.Set("Accept-Encoding", "gzip") // set by hand: no transparent decoding
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("want gzip, got %q", resp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var vehicles []engine.VehicleInfo
	if err := json.NewDecoder(zr).Decode(&vehicles); err != nil || len(vehicles) != 1 || vehicles[0].StartDate != "20261113" {
		t.Fatalf("vehicles: %+v %v", vehicles, err)
	}

	// One trip's row at a stop: out1 (14:33) waits for 3429, ready 14:43.
	r2, err := http.Get(srv.URL + "/v1/stops/rome_A/departures?trip=" + url.QueryEscape("20261113_14:33_rome_out1"))
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	var b engine.Board
	if err := json.NewDecoder(r2.Body).Decode(&b); err != nil {
		t.Fatal(err)
	}
	if len(b.StopTimes) != 1 || b.StopTimes[0].DepartureTimestampReason != engine.ReasonInferred ||
		!b.StopTimes[0].Departure.Equal(g.At(14, 43, 0)) || b.StopTimes[0].Vehicle.ID != "3429" {
		t.Fatalf("trip row: %+v", b.StopTimes)
	}

	// The whole trip: every stop, the expected bus.
	r3, err := http.Get(srv.URL + "/v1/trips/" + url.PathEscape("20261113_14:33_rome_out1"))
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Body.Close()
	var tv engine.TripView
	if err := json.NewDecoder(r3.Body).Decode(&tv); err != nil {
		t.Fatal(err)
	}
	if len(tv.StopTimes) != 3 || tv.Vehicle == nil || tv.Vehicle.ID != "3429" || tv.StopTimes[2].StopID != "rome_C" ||
		!tv.StopTimes[2].Arrival.Equal(g.At(15, 0, 0)) {
		t.Fatalf("trip: %+v", tv)
	}
	if r4, _ := http.Get(srv.URL + "/v1/trips/zz_nope"); r4.StatusCode != 404 {
		t.Fatalf("unknown trip: %d", r4.StatusCode)
	}
}

func TestPlacesOff(t *testing.T) {
	srv, _, _ := setup(t)
	for _, path := range []string{"/v1/places/autocomplete?q=colosseo", "/v1/places/google:P1"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]string
		json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotImplemented || body["error"] != "unavailable" {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, body)
		}
	}
}

func TestTripsByNumberEndpoint(t *testing.T) {
	srv, _, _ := setup(t)
	resp, err := http.Get(srv.URL + "/v1/trips?number=12694")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got []engine.TripView
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || len(got) != 1 || got[0].TripID != "20261113_14:33_rome_out1" {
		t.Fatalf("status %d trips %+v", resp.StatusCode, got)
	}
	resp2, err := http.Get(srv.URL + "/v1/trips?number=")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 400 {
		t.Fatalf("no number: status %d", resp2.StatusCode)
	}
}

// A board takes lines=, to=, from= and perLine= (GET: lines comma-separated;
// topic: ";"); "to" carries the arrival there. Bad values are a 400, on the
// GET endpoint and when subscribing.
func TestBoardQueryParams(t *testing.T) {
	srv, _, _ := setup(t)
	get := func(path string) (int, []map[string]json.RawMessage) {
		t.Helper()
		r, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var b struct{ StopTimes []map[string]json.RawMessage }
		json.NewDecoder(r.Body).Decode(&b)
		return r.StatusCode, b.StopTimes
	}
	ids := func(rows []map[string]json.RawMessage) []string {
		out := []string{}
		for _, r := range rows {
			var id string
			json.Unmarshal(r["gtfsTripId"], &id)
			out = append(out, id)
		}
		return out
	}
	// 14:30: out1 14:33 A, 14:40 B; out2 14:49 A, 14:56 B; out3 15:05 A.
	code, rows := get("/v1/stops/rome_A/departures?lines=60,61&to=rome_B&from=2026-11-13T14:45:00%2B01:00&window=10m&perLine=2")
	if code != 200 || !slices.Equal(ids(rows), []string{"out2", "out3"}) {
		t.Fatalf("GET: %d %v", code, ids(rows))
	}
	var to map[string]time.Time
	if err := json.Unmarshal(rows[0]["to"], &to); err != nil || len(to) != 2 ||
		!to["arrival"].Equal(g.At(14, 56, 0)) || !to["scheduledArrival"].Equal(g.At(14, 56, 0)) {
		t.Fatalf("to: %s", rows[0]["to"])
	}
	if code, rows := get("/v1/stops/rome_A/departures?window=10m"); code != 200 || rows[0]["to"] != nil {
		t.Fatalf("to without to=: %d %s", code, rows[0]["to"])
	}
	if code, rows := get("/v1/stops/rome_A/departures?lines=61"); code != 200 || len(rows) != 0 {
		t.Fatalf("lines=61: %d %v", code, ids(rows))
	}
	for _, q := range []string{"perLine=-1", "perLine=x", "perLine=201", "from=soon", "from=2026-11-15T14:45:00%2B01:00",
		"to=rome_ZZ", "to=other_B", "lines=60,,61"} {
		if code, _ := get("/v1/stops/rome_A/departures?" + q); code != 400 {
			t.Errorf("%s: got %d, want 400", q, code)
		}
	}

	topic := "departures=rome_A,lines=60;61,to=rome_B,from=2026-11-13T14:45:00+01:00,window=10m,perLine=2"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	var streamID string
	for streamID == "" && sc.Scan() {
		if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var h struct{ ID string }
			json.Unmarshal([]byte(d), &h)
			streamID = h.ID
		}
	}
	post := func(add string) int {
		t.Helper()
		body, _ := json.Marshal(map[string][]string{"add": {add}})
		r, err := http.Post(srv.URL+"/v1/stream/"+streamID+"/topics", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	for _, bad := range []string{"departures=rome_A,to=rome_ZZ", "departures=rome_A,perLine=-1", "departures=rome_A,from=x",
		"departures=rome_A,lines=60;", "departures=rome_A,colour=red"} {
		if code := post(bad); code != 400 {
			t.Errorf("%s: got %d, want 400", bad, code)
		}
	}
	if code := post(topic); code != 204 {
		t.Fatalf("subscribe: %d", code)
	}
	for sc.Scan() {
		d, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var e struct {
			Topic string
			Data  struct{ StopTimes []map[string]json.RawMessage }
		}
		json.Unmarshal([]byte(d), &e)
		if e.Topic != topic {
			t.Fatalf("event for %q", e.Topic)
		}
		if got := ids(e.Data.StopTimes); !slices.Equal(got, []string{"out2", "out3"}) || e.Data.StopTimes[1]["to"] == nil {
			t.Fatalf("topic: %v", got)
		}
		return
	}
	t.Fatal("no event")
}
