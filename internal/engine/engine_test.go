package engine_test

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	rt "github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"google.golang.org/protobuf/proto"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	g "git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

const (
	stopped = rt.VehiclePosition_STOPPED_AT
	transit = rt.VehiclePosition_IN_TRANSIT_TO
)

type fixture struct {
	t   *testing.T
	src *engine.Source
	now time.Time
}

func newFixture(t *testing.T, quirks bool, firstOnly bool) *fixture {
	t.Helper()
	cfg, err := config.Parse([]byte(`sources: [{id: rome, transitous_feed_id: it-Lazio-Rome, static: {url: x}}]`))
	if err != nil {
		t.Fatal(err)
	}
	sc := cfg.Sources[0]
	sc.Quirks.Ghosts.Enabled = quirks
	sc.Quirks.Inference.Enabled = quirks
	sc.Quirks.Inference.FirstOnly = firstOnly
	fx := &fixture{t: t, now: g.At(14, 30, 0)}
	fx.src = engine.NewSource(sc, "")
	fx.src.Now = func() time.Time { return fx.now }
	f, err := gtfs.Load(g.Zip(g.Line60), nil, "v1")
	if err != nil {
		t.Fatal(err)
	}
	fx.src.SetStatic(f)
	return fx
}

func (fx *fixture) vehicles(vs ...g.VP) {
	ts, parsed, err := live.ParseVehicles(g.Vehicles(fx.now, vs...))
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.src.ApplyVehicles(ts, parsed)
}

func (fx *fixture) tripUpdates(tus ...g.TU) {
	raw := g.TripUpdates(fx.now, tus...)
	ts, parsed, err := live.ParseTripUpdates(raw)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.src.ApplyTripUpdates(ts, parsed, raw)
}

// board returns the departures at stop by GTFS trip id.
func (fx *fixture) board(stop string) map[string]engine.StopTime {
	fx.t.Helper()
	b, err := fx.src.Departures(stop, engine.BoardQuery{N: 50, Window: 3 * time.Hour})
	if err != nil {
		fx.t.Fatal(err)
	}
	out := map[string]engine.StopTime{}
	for _, d := range b.StopTimes {
		out[d.GTFSTripID] = d
	}
	return out
}

// order returns the trips on stop's board within window, in its order.
func (fx *fixture) order(stop string, window time.Duration) []string {
	fx.t.Helper()
	b, err := fx.src.Departures(stop, engine.BoardQuery{N: 50, Window: window})
	if err != nil {
		fx.t.Fatal(err)
	}
	var ids []string
	for _, d := range b.StopTimes {
		ids = append(ids, d.GTFSTripID)
	}
	return ids
}

// timetable swaps in Line60 with its stop_times.txt edited by r.
func (fx *fixture) timetable(r *strings.Replacer) {
	fx.t.Helper()
	files := maps.Clone(g.Line60)
	files["stop_times.txt"] = r.Replace(files["stop_times.txt"])
	f, err := gtfs.Load(g.Zip(files), nil, "v2")
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.src.SetStatic(f)
}

func TestBoardTripShortName(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 30, 0)
	b := fx.board("it-Lazio-Rome_A")
	if b["out1"].TripShortName != "12694" || b["out2"].TripShortName != "" {
		t.Fatalf("tripShortName: out1 %q out2 %q", b["out1"].TripShortName, b["out2"].TripShortName)
	}
}

func TestBoardTimetableOnly(t *testing.T) {
	fx := newFixture(t, false, false)
	b := fx.board("A")
	if len(b) != 4 {
		t.Fatalf("want out1..out3 and in2's arrival (in1 arrived at 14:25), got %v", keys(b))
	}
	d := b["out1"]
	if d.DepartureTimestampReason != engine.ReasonNoRT || d.RealTime || !d.Departure.Equal(g.At(14, 33, 0)) {
		t.Fatalf("out1: %+v", d)
	}
	if d.TripID != "20261113_14:33_it-Lazio-Rome_out1" || d.TripFrom.StopID != "it-Lazio-Rome_A" {
		t.Fatalf("Transitous ids: %s %s", d.TripID, d.TripFrom.StopID)
	}
	// Transitous-prefixed stop id works too.
	if len(fx.board("it-Lazio-Rome_A")) != 4 {
		t.Fatal("prefixed stop id not accepted")
	}
}

// A bus waiting at its first stop: the operator's forecast slides with the
// clock and can be a little in the past. It must stay listed (stop 71527,
// bus 5039 on line 60).
func TestWaitingBusAtTerminusStaysListed(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 44, 57)
	fx.tripUpdates(g.TU{Trip: "out1", Vehicle: "5039", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(14, 44, 0)}}})
	fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 1, Status: stopped, Lat: 41.9, Lon: 12.5})
	d, ok := fx.board("A")["out1"]
	if !ok {
		t.Fatal("waiting bus dropped from the board")
	}
	if !d.RealTime || d.DepartureTimestampReason != engine.ReasonPredicted || d.Vehicle == nil || *d.Vehicle.Started {
		t.Fatalf("want live, not started: %+v %+v", d, d.Vehicle)
	}

	// Once it has left, it's gone from A.
	fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 2, Status: transit, Lat: 41.905, Lon: 12.505})
	if _, ok := fx.board("A")["out1"]; ok {
		t.Fatal("departed bus still listed at its first stop")
	}
}

func TestPredictedPropagatedPassed(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 34, 0)
	fx.tripUpdates(g.TU{Trip: "out1", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(14, 38, 0)}}})
	a := fx.board("A")["out1"]
	if a.DepartureTimestampReason != engine.ReasonPredicted || !a.Departure.Equal(g.At(14, 38, 0)) {
		t.Fatalf("A: %+v", a)
	}
	b := fx.board("B")["out1"]
	if b.DepartureTimestampReason != engine.ReasonPropagated || !b.Departure.Equal(g.At(14, 45, 0)) {
		t.Fatalf("B: want 14:45 propagated, got %s %s", b.DepartureTimestampReason, b.Departure.In(g.Rome))
	}
	if c := fx.board("C")["out1"]; !c.Departure.IsZero() || c.DepartureTimestampReason != engine.ReasonPropagated || !c.Arrival.Equal(g.At(14, 55, 0)) {
		t.Fatalf("C is the end of out1: want its arrival only, 14:55 propagated, got %+v", c)
	}
	fx.tripUpdates(g.TU{Trip: "out1", Updates: []g.STU{{Seq: 2, Stop: "B", Time: g.At(14, 45, 0)}}})
	if _, ok := fx.board("A")["out1"]; ok {
		t.Fatal("A: predictions start after A, the bus has passed it")
	}
}

// A bus heading to the terminus makes the next departure on time (red),
// vanishes near the end (ghost) and still holds it, then reappears on it.
func TestGhostHoldsDepartureUntilBusReappears(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 36, 0)
	fx.tripUpdates(g.TU{Trip: "in2", Vehicle: "2110", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 41, 0), NoData: true}}})
	fx.vehicles(g.VP{Label: "2110", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit, Lat: 41.905, Lon: 12.505})

	d := fx.board("A")["out2"]
	if d.DepartureTimestampReason != engine.ReasonInferred || !d.Departure.Equal(g.At(14, 49, 0)) || d.Vehicle == nil || d.Vehicle.ID != "2110" {
		t.Fatalf("want out2 inferred on time with 2110: %+v %+v", d, d.Vehicle)
	}
	if o3 := fx.board("A")["out3"]; o3.DepartureTimestampReason != engine.ReasonNoRT {
		t.Fatalf("first only: out3 should stay scheduled, got %s", o3.DepartureTimestampReason)
	}

	// 2110 vanishes one stop before the end.
	fx.now = g.At(14, 38, 0)
	fx.tripUpdates()
	fx.vehicles()
	if st := fx.src.Status(); st.Ghosts != 1 {
		t.Fatalf("want 1 ghost, got %d", st.Ghosts)
	}
	d = fx.board("A")["out2"]
	if d.DepartureTimestampReason != engine.ReasonInferred || d.Vehicle.ID != "2110" {
		t.Fatalf("ghost should still hold out2: %+v", d)
	}

	// The driver sets the next trip: the bus is back, waiting at A.
	fx.now = g.At(14, 47, 0)
	fx.vehicles(g.VP{Label: "2110", Trip: "out2", Route: "60", Seq: 1, Status: stopped, Lat: 41.9, Lon: 12.5})
	if st := fx.src.Status(); st.Ghosts != 0 {
		t.Fatalf("ghost should be gone, got %d", st.Ghosts)
	}
	d = fx.board("A")["out2"]
	if d.Vehicle == nil || d.Vehicle.Started == nil || *d.Vehicle.Started {
		t.Fatalf("want 2110 on out2, not started: %+v", d.Vehicle)
	}
}

func TestGhostExpires(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 36, 0)
	fx.vehicles(g.VP{Label: "2110", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit})
	fx.now = g.At(14, 37, 0)
	fx.vehicles()
	if fx.src.Status().Ghosts != 1 {
		t.Fatal("want a ghost")
	}
	fx.now = g.At(14, 53, 0) // > 15 min
	fx.vehicles()
	if n := fx.src.Status().Ghosts; n != 0 {
		t.Fatalf("ghost should have expired, %d left", n)
	}
}

func TestVanishedFarFromEndIsNoGhost(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.src.Cfg.Quirks.Ghosts.MaxStopsLeft = 1
	fx.now = g.At(14, 21, 0)
	fx.vehicles(g.VP{Label: "2110", Trip: "in2", Route: "60", Dir: 1, Seq: 1, Status: stopped})
	fx.vehicles()
	if n := fx.src.Status().Ghosts; n != 0 {
		t.Fatalf("2 stops left with max 1: no ghost, got %d", n)
	}
}

// A bus arriving late: the departure is inferred delayed (purple) at the
// terminus and along the line, unless too far away to be useful.
func TestInferredDelayedAndMaxWait(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 40, 0)
	fx.tripUpdates(g.TU{Trip: "in2", Vehicle: "3429", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 58, 0)}}})
	fx.vehicles(g.VP{Label: "3429", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit})

	a := fx.board("A")["out2"] // 14:49, bus ready 14:58 + 3 = 15:01
	if a.DepartureTimestampReason != engine.ReasonInferred || !a.Departure.Equal(g.At(15, 1, 0)) {
		t.Fatalf("A: want inferred 15:01, got %s %s", a.DepartureTimestampReason, a.Departure.In(g.Rome))
	}
	b := fx.board("B")["out2"] // 14:56 + 12 = 15:08, 28 min away
	if b.DepartureTimestampReason != engine.ReasonInferred || !b.Departure.Equal(g.At(15, 8, 0)) {
		t.Fatalf("B: want inferred 15:08, got %s %s", b.DepartureTimestampReason, b.Departure.In(g.Rome))
	}
	fx.src.Cfg.Quirks.Inference.MaxWait.Duration = 25 * time.Minute
	b = fx.board("B")["out2"] // 28 min away > 25
	if b.DepartureTimestampReason != engine.ReasonNoRT || !b.Departure.Equal(g.At(14, 56, 0)) {
		t.Fatalf("B: beyond max_wait, want scheduled 14:56, got %s %s", b.DepartureTimestampReason, b.Departure.In(g.Rome))
	}
}

// First only: a later on-time departure wins over an earlier delayed one.
func TestFirstOnlyPrefersOnTime(t *testing.T) {
	for _, firstOnly := range []bool{true, false} {
		fx := newFixture(t, true, firstOnly)
		fx.now = g.At(14, 40, 0)
		fx.tripUpdates(
			g.TU{Trip: "in1", Vehicle: "X", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 58, 0)}}},
			g.TU{Trip: "in2", Vehicle: "Y", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 59, 0)}}},
		)
		fx.vehicles(
			g.VP{Label: "X", Trip: "in1", Route: "60", Dir: 1, Seq: 2, Status: transit},
			g.VP{Label: "Y", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit},
		)
		b := fx.board("A")
		o2, o3 := b["out2"].DepartureTimestampReason, b["out3"].DepartureTimestampReason
		if firstOnly && (o2 != engine.ReasonNoRT || o3 != engine.ReasonInferred) {
			t.Fatalf("first only: want out2 scheduled, out3 inferred; got %s, %s", o2, o3)
		}
		if !firstOnly && (o2 != engine.ReasonInferred || o3 != engine.ReasonInferred) {
			t.Fatalf("all: want both inferred; got %s, %s", o2, o3)
		}
		if !b["out3"].Departure.Equal(g.At(15, 5, 0)) {
			t.Fatalf("out3 on time (Y ready 15:02): %s", b["out3"].Departure.In(g.Rome))
		}
	}
}

// None if waiting: a live departure not yet left (bus at the terminus, or a
// forecast with no bus yet) stops any inference at that terminus; a bus
// already on its way does not. Two buses come back to A (Y, Z), so without
// the option one is left for a timetable departure in every case.
func TestNoneIfWaiting(t *testing.T) {
	cases := []struct {
		name     string
		tus      []g.TU
		vehicles []g.VP
		inferred bool
	}{
		{"nothing live at A", nil, nil, true},
		{"bus waiting at A", nil, []g.VP{{Label: "X", Trip: "out2", Route: "60", Seq: 1, Status: stopped}}, false},
		{"forecast without bus", []g.TU{{Trip: "out2", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(14, 50, 0)}}}}, nil, false},
		{"bus on its way", nil, []g.VP{{Label: "X", Trip: "out1", Route: "60", Seq: 2, Status: transit}}, true},
	}
	for _, c := range cases {
		for _, on := range []bool{true, false} {
			fx := newFixture(t, true, false)
			fx.src.Cfg.Quirks.Inference.NoneIfWaiting = on
			fx.now = g.At(14, 40, 0)
			fx.tripUpdates(append([]g.TU{
				{Trip: "in2", Vehicle: "Y", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 58, 0)}}},
				{Trip: "in1", Vehicle: "Z", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(15, 0, 0)}}},
			}, c.tus...)...)
			fx.vehicles(append([]g.VP{
				{Label: "Y", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit},
				{Label: "Z", Trip: "in1", Route: "60", Dir: 1, Seq: 2, Status: transit},
			}, c.vehicles...)...)
			b := fx.board("A")
			got := b["out2"].DepartureTimestampReason == engine.ReasonInferred || b["out3"].DepartureTimestampReason == engine.ReasonInferred
			if want := c.inferred || !on; got != want {
				t.Errorf("%s (none_if_waiting %v): inferred at A %v, want %v", c.name, on, got, want)
			}
		}
	}
}

// Missing bus: a timetable-only trip that should have left its first stop
// over a minute ago with no bus and no forecast is NO_BUS, at every stop
// and in the trip view; not when it has a bus, a forecast or an inferred
// bus, not before it is due, not with the option off or a feed stale.
func TestMissingBus(t *testing.T) {
	other := g.VP{Label: "Z", Trip: "in1", Route: "60", Dir: 1, Seq: 2, Status: transit} // keeps the feed fresh
	cases := []struct {
		name     string
		on       bool
		fresh    bool
		vehicles []g.VP
		tus      []g.TU
		noBus    bool
	}{
		{"no bus, no forecast", true, true, nil, nil, true},
		{"option off", false, true, nil, nil, false},
		{"feeds stale", true, false, nil, nil, false},
		{"bus on it", true, true, []g.VP{{Label: "X", Trip: "out2", Route: "60", Seq: 1, Status: stopped}}, nil, false},
		{"forecast", true, true, nil, []g.TU{{Trip: "out2", Updates: []g.STU{{Seq: 2, Stop: "B", Time: g.At(15, 0, 0)}}}}, false},
	}
	for _, c := range cases {
		fx := newFixture(t, false, false)
		fx.src.Cfg.Quirks.MissingBus.Enabled = c.on
		fx.src.Cfg.Quirks.MissingBus.After.Duration = time.Minute
		fx.now = g.At(14, 51, 0) // out2 left A at 14:49, out3 leaves at 15:05
		if c.fresh {
			fx.vehicles(append([]g.VP{other}, c.vehicles...)...)
			fx.tripUpdates(c.tus...)
		}
		b := fx.board("B")
		if got := b["out2"].DepartureTimestampReason; (got == engine.ReasonNoBus) != c.noBus {
			t.Errorf("%s: out2 at B %s, want NO_BUS %v", c.name, got, c.noBus)
		}
		if r := b["out3"].DepartureTimestampReason; r != engine.ReasonNoRT {
			t.Errorf("%s: out3 not due yet, got %s", c.name, r)
		}
		if c.noBus {
			v, err := fx.src.Trip("20261113_14:49_it-Lazio-Rome_out2", "", "")
			if err != nil {
				t.Fatal(err)
			}
			for i, st := range v.StopTimes {
				if st.DepartureTimestampReason != engine.ReasonNoBus || !st.Departure.Equal(st.ScheduledDeparture) {
					t.Errorf("trip view stop %d: %s %s", i, st.DepartureTimestampReason, st.Departure)
				}
			}
		}
	}
	// Within After of its start: still timetable.
	fx := newFixture(t, false, false)
	fx.src.Cfg.Quirks.MissingBus.Enabled = true
	fx.src.Cfg.Quirks.MissingBus.After.Duration = time.Minute
	fx.now = g.At(14, 49, 30)
	fx.vehicles(other)
	fx.tripUpdates()
	if r := fx.board("B")["out2"].DepartureTimestampReason; r != engine.ReasonNoRT {
		t.Errorf("30 s after its start: got %s", r)
	}
}

// An inferred departure (a known bus should run it) stays INFERRED even when
// its timetable start has passed.
func TestMissingBusNotWhenInferred(t *testing.T) {
	fx := newFixture(t, true, false)
	fx.src.Cfg.Quirks.MissingBus.Enabled = true
	fx.now = g.At(14, 49, 30)
	fx.tripUpdates(g.TU{Trip: "in2", Vehicle: "Y", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 52, 0)}}})
	fx.vehicles(g.VP{Label: "Y", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit})
	if r := fx.board("B")["out2"].DepartureTimestampReason; r != engine.ReasonInferred {
		t.Fatalf("out2: want INFERRED, got %s", r)
	}
}

// Late buses: a trip due at a stop more than 90 minutes ago by the
// timetable is on the stop's board when it has a bus or a forecast and
// late_buses is on; never without live data, never with the option off.
func TestLateBusesOnTheBoard(t *testing.T) {
	cases := []struct {
		name    string
		on      bool
		tu, bus bool
		onBoard bool
	}{
		{"forecast and bus", true, true, true, true},
		{"forecast only", true, true, false, true},
		{"option off", false, true, true, false},
		{"no live data", true, false, false, false},
	}
	for _, c := range cases {
		fx := newFixture(t, false, false)
		fx.src.Cfg.Quirks.LateBuses.Enabled = c.on
		fx.src.Cfg.Quirks.LateBuses.Lookback.Duration = 12 * time.Hour
		fx.now = g.At(16, 20, 0) // out1 was due at B at 14:40, 100 minutes ago
		var tus []g.TU
		if c.tu {
			tus = append(tus, g.TU{Trip: "out1", Updates: []g.STU{{Seq: 2, Stop: "B", Time: g.At(16, 25, 0)}}})
		}
		vs := []g.VP{{Label: "Z", Trip: "in2", Route: "60", Dir: 1, Seq: 3, Status: stopped}} // keeps the feed fresh
		if c.bus {
			vs = append(vs, g.VP{Label: "X", Trip: "out1", Route: "60", Seq: 2, Status: transit})
		}
		fx.vehicles(vs...)
		fx.tripUpdates(tus...)
		d, ok := fx.board("B")["out1"]
		if ok != c.onBoard {
			t.Errorf("%s: out1 on B's board %v, want %v", c.name, ok, c.onBoard)
		}
		if ok && !d.Departure.Equal(g.At(16, 25, 0)) {
			t.Errorf("%s: out1 at %s, want its live 16:25", c.name, d.Departure.In(g.Rome))
		}
	}
}

// Where a trip ends nothing leaves: the stop's board lists the trip's
// arrival, without departure fields, timed like any other stop (live,
// propagated, timetable) and with the trip's bus and state.
func TestBoardListsArrivalsWhereTripsEnd(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 34, 0)
	fx.tripUpdates(g.TU{Trip: "out1", Vehicle: "5039", Updates: []g.STU{{Seq: 2, Stop: "B", Time: g.At(14, 45, 0)}}})
	fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 2, Status: transit, Lat: 41.905, Lon: 12.505})
	b := fx.board("C")
	c, ok := b["out1"]
	if !ok {
		t.Fatalf("out1 ends at C: want its arrival on C's board, got %v", keys(b))
	}
	if !c.Departure.IsZero() || !c.ScheduledDeparture.IsZero() {
		t.Fatalf("arrival only: departure %s, scheduled %s", c.Departure, c.ScheduledDeparture)
	}
	if !c.Arrival.Equal(g.At(14, 55, 0)) || !c.ScheduledArrival.Equal(g.At(14, 50, 0)) || !c.At().Equal(c.Arrival) || !c.RealTime ||
		c.DepartureTimestampReason != engine.ReasonPropagated || c.Vehicle == nil || c.Vehicle.ID != "5039" {
		t.Fatalf("out1 at C: want 14:55 propagated with 5039, got %+v %+v", c, c.Vehicle)
	}
	if o2 := b["out2"]; !o2.Departure.IsZero() || !o2.Arrival.Equal(g.At(15, 6, 0)) || o2.DepartureTimestampReason != engine.ReasonNoRT {
		t.Fatalf("out2 at C: want its timetable arrival 15:06, got %+v", o2)
	}
	// The trip view keeps all four times at the last stop.
	v, err := fx.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if last := v.StopTimes[2]; !last.ScheduledDeparture.Equal(g.At(14, 50, 0)) || !last.Departure.Equal(g.At(14, 55, 0)) {
		t.Fatalf("trip view at C: %+v", last)
	}

	// A prediction for C itself; out2 should have left A at 14:49 and has
	// no bus: NO_BUS at its end too.
	fx.src.Cfg.Quirks.MissingBus.Enabled = true
	fx.src.Cfg.Quirks.MissingBus.After.Duration = time.Minute
	fx.now = g.At(14, 51, 0)
	fx.tripUpdates(g.TU{Trip: "out1", Vehicle: "5039", Updates: []g.STU{{Seq: 3, Stop: "C", Time: g.At(14, 54, 0)}}})
	fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 3, Status: transit, Lat: 41.915, Lon: 12.515})
	b = fx.board("C")
	if c := b["out1"]; c.DepartureTimestampReason != engine.ReasonPredicted || !c.Arrival.Equal(g.At(14, 54, 0)) {
		t.Fatalf("out1 at C: want predicted 14:54, got %+v", c)
	}
	if r := b["out2"].DepartureTimestampReason; r != engine.ReasonNoBus {
		t.Fatalf("out2 at C: want NO_BUS, got %s", r)
	}
	// Gone 30 s after its arrival.
	fx.now = g.At(14, 54, 31)
	fx.tripUpdates(g.TU{Trip: "out1", Vehicle: "5039", Updates: []g.STU{{Seq: 3, Stop: "C", Time: g.At(14, 54, 0)}}})
	if _, ok := fx.board("C")["out1"]; ok {
		t.Fatal("out1 arrived at C at 14:54: still listed")
	}
}

// Window, order, "gone" and lookback go by the arrival where a trip ends,
// also when the timetable has a later departure there: in2 reaches A at
// 14:40 and "leaves" at 14:50.
func TestArrivalRowsGoByTheArrival(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.timetable(strings.NewReplacer("in2,14:40:00,14:40:00,A,3", "in2,14:40:00,14:50:00,A,3"))
	fx.now = g.At(14, 30, 0)
	if got := fx.order("A", time.Hour); !slices.Equal(got, []string{"out1", "in2", "out2", "out3"}) {
		t.Errorf("A: %v, want in2 at its arrival, before out2 (14:49)", got)
	}
	if got := fx.order("A", 15*time.Minute); !slices.Equal(got, []string{"out1", "in2"}) {
		t.Errorf("A within 15 min (to 14:45): %v, want in2 in", got)
	}
	// Live: in2 reaches A at 14:52, after out2, past a 20 min window.
	fx.tripUpdates(g.TU{Trip: "in2", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 52, 0)}}})
	if got := fx.order("A", time.Hour); !slices.Equal(got, []string{"out1", "out2", "in2", "out3"}) {
		t.Errorf("in2 at 14:52: %v", got)
	}
	if got := fx.order("A", 20*time.Minute); !slices.Equal(got, []string{"out1", "out2"}) {
		t.Errorf("in2 at 14:52, window to 14:50: %v", got)
	}
	// Gone 30 s after the arrival, whatever the departure says.
	fx.now = g.At(14, 41, 0)
	fx.tripUpdates()
	if got := fx.order("A", time.Hour); slices.Contains(got, "in2") {
		t.Errorf("in2 arrived at 14:40, still listed at 14:41: %v", got)
	}
	// Arrived 100 min ago by the timetable (its departure, 90 min ago, would
	// be within the board's lookback): listed only with a forecast and
	// late_buses on.
	fx.now = g.At(16, 20, 0)
	for _, on := range []bool{false, true} {
		fx.src.Cfg.Quirks.LateBuses.Enabled = on
		fx.src.Cfg.Quirks.LateBuses.Lookback.Duration = 12 * time.Hour
		fx.tripUpdates(g.TU{Trip: "in2", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(16, 25, 0)}}})
		if got := slices.Contains(fx.order("A", time.Hour), "in2"); got != on {
			t.Errorf("late_buses %v: in2 listed %v", on, got)
		}
	}
}

// Nobody gets on where a trip ends, so its pickup_type there doesn't
// matter; a trip that lets nobody off there (drop_off_type 1) is not listed.
func TestArrivalRowsDropOff(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.timetable(strings.NewReplacer(
		"stop_sequence\n", "stop_sequence,pickup_type,drop_off_type\n",
		"out1,14:50:00,14:50:00,C,3", "out1,14:50:00,14:50:00,C,3,1,0",
		"out2,15:06:00,15:06:00,C,3", "out2,15:06:00,15:06:00,C,3,0,1",
	))
	if got := fx.order("C", time.Hour); !slices.Equal(got, []string{"out1", "out3"}) {
		t.Fatalf("C: %v, want out1 (no pickup at its end) and out3, not out2 (no drop-off)", got)
	}
}

func TestVehiclesByLineAndArea(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.vehicles(
		g.VP{Label: "1", Trip: "out1", Route: "60", Seq: 2, Lat: 41.905, Lon: 12.505},
		g.VP{Label: "2", Trip: "zzz", Route: "999", Seq: 2, Lat: 45, Lon: 9},
	)
	if vs := fx.src.Vehicles(engine.VehicleFilter{Line: "it-Lazio-Rome_60"}); len(vs) != 1 || vs[0].ID != "1" || vs[0].Headsign != "P.ZA VENEZIA" || vs[0].TripShortName != "12694" || !*vs[0].Started {
		t.Fatalf("line 60: %+v", vs)
	}
	box := engine.BBox{MinLat: 44, MinLon: 8, MaxLat: 46, MaxLon: 10}
	if vs := fx.src.Vehicles(engine.VehicleFilter{Box: &box}); len(vs) != 1 || vs[0].ID != "2" {
		t.Fatalf("area: %+v", vs)
	}
}

func TestCorrectedTripUpdatesCarryInferred(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 40, 0)
	fx.tripUpdates(g.TU{Trip: "in2", Vehicle: "3429", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 58, 0)}}})
	fx.vehicles(g.VP{Label: "3429", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit})
	b, err := fx.src.CorrectedTripUpdates()
	if err != nil {
		t.Fatal(err)
	}
	var m rt.FeedMessage
	if err := proto.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range m.GetEntity() {
		if e.GetId() == "inferred:out2" {
			found = e.GetTripUpdate().GetDelay() == 12*60
		}
	}
	if len(m.GetEntity()) != 2 || !found {
		t.Fatalf("want upstream entity + inferred out2 (+12 min): %v", m.GetEntity())
	}
}

func keys(m map[string]engine.StopTime) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

// A frozen upstream: once its data is older than max_age it is ignored.
func TestStaleFeedIgnored(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 40, 0)
	fx.tripUpdates(g.TU{Trip: "out3", Vehicle: "1", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(15, 9, 0)}}})
	fx.vehicles(g.VP{Label: "1", Trip: "out3", Route: "60", Seq: 1, Status: stopped, Lat: 41.9, Lon: 12.5})
	if d := fx.board("A")["out3"]; d.DepartureTimestampReason != engine.ReasonPredicted {
		t.Fatalf("fresh: want predicted, got %s", d.DepartureTimestampReason)
	}
	fx.now = g.At(14, 51, 0) // 11 min later, no new version
	d := fx.board("A")["out3"]
	if d.DepartureTimestampReason != engine.ReasonNoRT || d.RealTime || d.Vehicle != nil || !d.Departure.Equal(g.At(15, 5, 0)) {
		t.Fatalf("stale: want timetable 15:05 without vehicle, got %s %s %+v", d.DepartureTimestampReason, d.Departure.In(g.Rome), d.Vehicle)
	}
	if vs := fx.src.Vehicles(engine.VehicleFilter{Line: "it-Lazio-Rome_60"}); len(vs) != 0 {
		t.Fatalf("stale: want no live buses, got %d", len(vs))
	}
	if st := fx.src.Status(); !st.VehiclesStale || !st.TripUpdatesStale || st.Inferred != 0 {
		t.Fatalf("status: %+v", st)
	}
}

// Buses missing after an upstream outage didn't vanish near a terminus.
func TestNoGhostsAfterOutage(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 36, 0)
	fx.vehicles(g.VP{Label: "2110", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit})
	fx.now = g.At(14, 50, 0) // next version 14 min later
	fx.vehicles()
	if n := fx.src.Status().Ghosts; n != 0 {
		t.Fatalf("want no ghost after an outage, got %d", n)
	}
}

func TestOccupancy(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 30, 0)
	fx.vehicles(
		g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 1, Status: stopped, Lat: 41.9, Lon: 12.5,
			Occupancy: rt.VehiclePosition_STANDING_ROOM_ONLY.Enum()},
		g.VP{Label: "5088", Trip: "out2", Route: "60", Seq: 1, Status: stopped, Lat: 41.9, Lon: 12.5,
			Occupancy: rt.VehiclePosition_NO_DATA_AVAILABLE.Enum()},
	)
	b := fx.board("A")
	if v := b["out1"].Vehicle; v == nil || v.OccupancyStatus != "STANDING_ROOM_ONLY" {
		t.Fatalf("out1 vehicle: %+v", v)
	}
	if v := b["out2"].Vehicle; v == nil || v.OccupancyStatus != "" {
		t.Fatalf("NO_DATA_AVAILABLE should be omitted: %+v", v)
	}
	occ := map[string]string{}
	for _, v := range fx.src.Vehicles(engine.VehicleFilter{Line: "it-Lazio-Rome_60"}) {
		occ[v.ID] = v.OccupancyStatus
	}
	if occ["5039"] != "STANDING_ROOM_ONLY" || occ["5088"] != "" {
		t.Fatalf("vehicles: %v", occ)
	}
}

// Following a ride: one trip's row at any of its stops, even after the bus
// has passed it (a board would drop it), with the bus and its position.
func TestTripAtStop(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 42, 0)
	fx.tripUpdates(g.TU{Trip: "out1", Updates: []g.STU{{Seq: 3, Stop: "C", Time: g.At(14, 53, 0)}}})
	fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 3, Status: transit, Lat: 41.915, Lon: 12.515})
	if _, ok := fx.board("B")["out1"]; ok {
		t.Fatal("the board at B should drop out1: its bus is past B")
	}
	b, err := fx.src.TripAt("it-Lazio-Rome_B", "20261113_14:33_it-Lazio-Rome_out1", "")
	if err != nil || len(b.StopTimes) != 1 {
		t.Fatalf("TripAt B: %+v %v", b, err)
	}
	r := b.StopTimes[0]
	if r.Vehicle == nil || r.Vehicle.ID != "5039" || r.Vehicle.Lat == 0 || r.StopID != "it-Lazio-Rome_B" {
		t.Fatalf("row at B: %+v %+v", r, r.Vehicle)
	}
	// At the end of the trip: the arrival, from the prediction.
	c, _ := fx.src.TripAt("it-Lazio-Rome_C", "20261113_14:33_it-Lazio-Rome_out1", "")
	if len(c.StopTimes) != 1 || !c.StopTimes[0].Arrival.Equal(g.At(14, 53, 0)) || !c.StopTimes[0].Departure.IsZero() ||
		c.StopTimes[0].DepartureTimestampReason != engine.ReasonPredicted {
		t.Fatalf("row at C: %+v", c.StopTimes)
	}
	// A trip that doesn't stop there: no row. Unknown trip: not found.
	if x, _ := fx.src.TripAt("it-Lazio-Rome_A", "20261113_14:05_it-Lazio-Rome_in1", ""); len(x.StopTimes) != 1 {
		t.Fatal("in1 ends at A: one row (its arrival)")
	}
	if _, err := fx.src.TripAt("it-Lazio-Rome_A", "nope", ""); err == nil {
		t.Fatal("unknown trip should be not found")
	}
	if !fx.src.Owns("20261113_14:33_it-Lazio-Rome_out1") || !fx.src.Owns("it-Lazio-Rome_A") || fx.src.Owns("it-Lazio-Cotral_A") {
		t.Fatal("Owns")
	}
}

// A trip id from another timetable version (Transitous lagging a feed that
// renumbers trips daily) is matched by run: day, start minute, stop, line.
func TestTripAtMatchesRunOfAnotherVersion(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 30, 0)
	fx.tripUpdates(g.TU{Trip: "out2", Updates: []g.STU{{Seq: 2, Stop: "B", Time: g.At(14, 58, 0)}}})
	// "old42" is out2 (14:49 from A) under yesterday's numbering.
	b, err := fx.src.TripAt("it-Lazio-Rome_B", "20261113_14:49_it-Lazio-Rome_old42", "it-Lazio-Rome_60")
	if err != nil || len(b.StopTimes) != 1 || b.StopTimes[0].GTFSTripID != "out2" || !b.StopTimes[0].Departure.Equal(g.At(14, 58, 0)) {
		t.Fatalf("run match with line: %+v %v", b, err)
	}
	if b, err := fx.src.TripAt("it-Lazio-Rome_B", "20261113_14:49_it-Lazio-Rome_old42", ""); err != nil || b.StopTimes[0].GTFSTripID != "out2" {
		t.Fatalf("unique run without line: %+v %v", b, err)
	}
	if _, err := fx.src.TripAt("it-Lazio-Rome_B", "20261113_14:49_it-Lazio-Rome_old42", "it-Lazio-Rome_61"); err == nil {
		t.Fatal("another line must not match")
	}
	if _, err := fx.src.TripAt("it-Lazio-Rome_B", "20261113_14:50_it-Lazio-Rome_old42", ""); err == nil {
		t.Fatal("another start minute must not match")
	}
	if _, err := fx.src.TripAt("it-Lazio-Rome_A", "20261112_14:49_it-Lazio-Rome_old42", ""); err != nil {
		t.Fatal("the service runs every day: the 12th matches too")
	}
}

// A whole trip: every stop with its time, the prediction carried forward,
// the bus once.
func TestTripView(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 34, 0)
	fx.tripUpdates(g.TU{Trip: "out1", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(14, 38, 0)}}})
	fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 1, Status: stopped, Lat: 41.9, Lon: 12.5})
	v, err := fx.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if err != nil || len(v.StopTimes) != 3 {
		t.Fatalf("Trip: %+v %v", v, err)
	}
	if v.GTFSTripID != "out1" || v.RouteShortName != "60" || v.TripShortName != "12694" || v.Vehicle == nil || v.Vehicle.ID != "5039" || v.Vehicle.Lat == 0 ||
		v.TripTo.StopID != "it-Lazio-Rome_C" {
		t.Fatalf("trip: %+v %+v", v, v.Vehicle)
	}
	a, b, c := v.StopTimes[0], v.StopTimes[1], v.StopTimes[2]
	if a.StopID != "it-Lazio-Rome_A" || a.Name != "LGO PUGLIESE" || a.StopSequence != 1 ||
		a.DepartureTimestampReason != engine.ReasonPredicted || !a.Departure.Equal(g.At(14, 38, 0)) {
		t.Fatalf("A: %+v", a)
	}
	if b.DepartureTimestampReason != engine.ReasonPropagated || !b.Departure.Equal(g.At(14, 45, 0)) || !b.ScheduledDeparture.Equal(g.At(14, 40, 0)) {
		t.Fatalf("B: %+v", b)
	}
	if c.StopSequence != 3 || !c.Arrival.Equal(g.At(14, 55, 0)) || !c.RealTime {
		t.Fatalf("C: %+v", c)
	}
	// Timetable only: every stop on the timetable, no bus.
	if v, err := fx.src.Trip("20261113_14:49_it-Lazio-Rome_out2", "", ""); err != nil || v.Vehicle != nil ||
		v.StopTimes[1].DepartureTimestampReason != engine.ReasonNoRT || !v.StopTimes[1].Departure.Equal(g.At(14, 56, 0)) {
		t.Fatalf("out2: %+v %v", v, err)
	}
	// Another timetable version: matched by run, given a stop it calls at.
	if v, err := fx.src.Trip("20261113_14:49_it-Lazio-Rome_old42", "it-Lazio-Rome_60", "it-Lazio-Rome_B"); err != nil || v.GTFSTripID != "out2" {
		t.Fatalf("run match: %+v %v", v, err)
	}
	if _, err := fx.src.Trip("20261113_14:49_it-Lazio-Rome_old42", "it-Lazio-Rome_60", ""); err == nil {
		t.Fatal("an unknown id without a stop is not found")
	}
}

// An inferred trip is inferred at every stop, with the delay of its first.
func TestTripViewInferred(t *testing.T) {
	fx := newFixture(t, true, false)
	fx.vehicles(g.VP{Label: "3429", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Lat: 41.905, Lon: 12.505})
	v, err := fx.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if err != nil || len(v.StopTimes) != 3 {
		t.Fatalf("Trip: %+v %v", v, err)
	}
	if v.Vehicle == nil || v.Vehicle.ID != "3429" {
		t.Fatalf("expected bus: %+v", v.Vehicle)
	}
	for i, want := range []time.Time{g.At(14, 43, 0), g.At(14, 50, 0), g.At(15, 0, 0)} {
		st := v.StopTimes[i]
		if st.DepartureTimestampReason != engine.ReasonInferred || st.RealTime || !st.Departure.Equal(want) || !st.Arrival.Equal(want) {
			t.Fatalf("stop %d: %+v, want %s", i, st, want)
		}
	}
}

// Rome marks the last stop of a trip "no data" (with the timetable time in
// it): the delay of the stop before carries on to it.
func TestNoDataStopTakesThePreviousDelay(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 34, 0)
	fx.tripUpdates(g.TU{Trip: "out1", Updates: []g.STU{
		{Seq: 2, Stop: "B", Time: g.At(14, 46, 0)},
		{Seq: 3, Stop: "C", Time: g.At(14, 50, 0), NoData: true},
	}})
	v, err := fx.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	c := v.StopTimes[2]
	if c.DepartureTimestampReason != engine.ReasonPropagated || !c.RealTime || !c.Arrival.Equal(g.At(14, 56, 0)) {
		t.Fatalf("C: want 14:56 propagated, got %+v", c)
	}
	// Nothing before it to carry on: the timetable, as before.
	fx.tripUpdates(g.TU{Trip: "out1", Updates: []g.STU{{Seq: 3, Stop: "C", Time: g.At(14, 50, 0), NoData: true}}})
	v, _ = fx.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if c := v.StopTimes[2]; c.RealTime || c.DepartureTimestampReason != engine.ReasonNoRT {
		t.Fatalf("C alone: %+v", c)
	}
}

// The bus a departure waits for is late, and the feed marks its last stop
// "no data" (with the timetable time in it): it reaches the terminus as
// late as its last real prediction says, not on time.
func TestInferredFromLastRealPrediction(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 40, 0)
	fx.tripUpdates(g.TU{Trip: "in2", Vehicle: "3429", Updates: []g.STU{
		{Seq: 2, Stop: "B", Time: g.At(14, 45, 0)}, // timetable 14:30, then 10 min to A
		{Seq: 3, Stop: "A", Time: g.At(14, 40, 0), NoData: true},
	}})
	fx.vehicles(g.VP{Label: "3429", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit})
	a := fx.board("A")["out2"] // 14:49, bus at A 14:55, ready 14:58
	if a.DepartureTimestampReason != engine.ReasonInferred || !a.Departure.Equal(g.At(14, 58, 0)) {
		t.Fatalf("A: want inferred 14:58, got %s %s", a.DepartureTimestampReason, a.Departure.In(g.Rome))
	}
}

// Rome, after midnight: some predictions have the right time on the wrong
// day. With the quirk they go to the day nearest the timetable; one that
// is still hours away is dropped; ordinary predictions are left alone.
func TestDayOffTimes(t *testing.T) {
	day := 24 * time.Hour
	updates := g.TU{Trip: "out1", Updates: []g.STU{
		{Seq: 1, Stop: "A", Time: g.At(14, 38, 0).Add(day)},               // a day late
		{Seq: 2, Stop: "B", Time: g.At(14, 45, 0).Add(-day)},              // a day early
		{Seq: 3, Stop: "C", Time: g.At(14, 50, 0).Add(day + 5*time.Hour)}, // not a day-off error
	}}
	fx := newFixture(t, false, false)
	fx.now = g.At(14, 34, 0)
	fx.src.Cfg.Quirks.DayOff.Enabled = true
	fx.tripUpdates(updates)
	v, err := fx.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := v.StopTimes[0], v.StopTimes[1], v.StopTimes[2]
	if a.DepartureTimestampReason != engine.ReasonPredicted || !a.Departure.Equal(g.At(14, 38, 0)) {
		t.Fatalf("A: want 14:38 today, got %s %s", a.DepartureTimestampReason, a.Departure.In(g.Rome))
	}
	if b.DepartureTimestampReason != engine.ReasonPredicted || !b.Departure.Equal(g.At(14, 45, 0)) {
		t.Fatalf("B: want 14:45 today, got %s %s", b.DepartureTimestampReason, b.Departure.In(g.Rome))
	}
	if c.DepartureTimestampReason != engine.ReasonPropagated || !c.Arrival.Equal(g.At(14, 55, 0)) {
		t.Fatalf("C: dropped, so B's 5 min carry on: want 14:55 propagated, got %s %s", c.DepartureTimestampReason, c.Arrival.In(g.Rome))
	}

	// A bus really 2 hours late is not touched.
	fx.tripUpdates(g.TU{Trip: "out1", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(16, 33, 0)}}})
	v, _ = fx.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if a := v.StopTimes[0]; !a.Departure.Equal(g.At(16, 33, 0)) {
		t.Fatalf("2 h late: got %s", a.Departure.In(g.Rome))
	}

	// Without the quirk the feed is served as it comes.
	off := newFixture(t, false, false)
	off.now = g.At(14, 34, 0)
	off.tripUpdates(updates)
	v, _ = off.src.Trip("20261113_14:33_it-Lazio-Rome_out1", "", "")
	if a := v.StopTimes[0]; !a.Departure.Equal(g.At(14, 38, 0).Add(day)) {
		t.Fatalf("quirk off: got %s", a.Departure.In(g.Rome))
	}
}

func TestTripsByNumber(t *testing.T) {
	fx := newFixture(t, false, false)
	got := fx.src.TripsByNumber("12694")
	if len(got) != 1 || got[0].GTFSTripID != "out1" || got[0].ServiceDate != "20261113" || got[0].TripShortName != "12694" ||
		len(got[0].StopTimes) != 3 {
		t.Fatalf("today's run: %+v", got)
	}
	if len(fx.src.TripsByNumber("99999")) != 0 || len(fx.src.TripsByNumber("")) != 0 {
		t.Fatal("unknown number found")
	}
	// Just after midnight: yesterday's run ended long ago, today's is listed.
	fx.now = time.Date(2026, 11, 14, 0, 10, 0, 0, g.Rome)
	got = fx.src.TripsByNumber("12694")
	if len(got) != 1 || got[0].ServiceDate != "20261114" {
		t.Fatalf("after midnight: %+v", got)
	}
}

// Rome's positions feed lags its trip updates: a bus that has left A is
// still "at A" in its position while the trip update predicts from B on.
// With current_stop_from_predictions it is served heading to B; it never
// goes back behind its position's stop.
func TestCurrentStopFromPredictions(t *testing.T) {
	setup := func(on bool, seq uint32, updates ...g.STU) *fixture {
		fx := newFixture(t, false, false)
		fx.now = g.At(14, 34, 0)
		fx.src.Cfg.Quirks.CurrentStop.Enabled = on
		fx.tripUpdates(g.TU{Trip: "out1", Vehicle: "5039", Updates: updates})
		fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: seq, Status: stopped, Lat: 41.9, Lon: 12.5})
		return fx
	}
	vehicle := func(fx *fixture) engine.VehicleInfo {
		t.Helper()
		vs := fx.src.Vehicles(engine.VehicleFilter{})
		if len(vs) != 1 {
			t.Fatalf("want 1 vehicle, got %d", len(vs))
		}
		return vs[0]
	}
	fromB := []g.STU{{Seq: 2, Stop: "B", Time: g.At(14, 40, 0)}, {Seq: 3, Stop: "C", Time: g.At(14, 50, 0)}}

	fx := setup(true, 1, fromB...)
	v := vehicle(fx)
	if v.CurrentStopSequence != 2 || v.StopID != "it-Lazio-Rome_B" || v.CurrentStatus != "" || !*v.Started {
		t.Fatalf("A dropped from the predictions: want heading to B, started; got seq %d stop %q status %q started %v",
			v.CurrentStopSequence, v.StopID, v.CurrentStatus, *v.Started)
	}
	b := fx.board("B")["out1"]
	if b.Vehicle == nil || b.Vehicle.CurrentStopSequence != 2 || !*b.Vehicle.Started {
		t.Fatalf("board at B: want the bus heading to B, got %+v", b.Vehicle)
	}
	if _, ok := fx.board("A")["out1"]; ok {
		t.Fatal("bus past A still listed at A")
	}

	// The trip update lags instead: the position's stop stays.
	v = vehicle(setup(true, 2, g.STU{Seq: 1, Stop: "A", Time: g.At(14, 33, 0)}, fromB[0], fromB[1]))
	if v.CurrentStopSequence != 2 || v.CurrentStatus != "STOPPED_AT" {
		t.Fatalf("trip update behind the position: want seq 2 as fed, got %d %q", v.CurrentStopSequence, v.CurrentStatus)
	}

	// Waiting at A, A still predicted: still at A, not started.
	v = vehicle(setup(true, 1, g.STU{Seq: 1, Stop: "A", Time: g.At(14, 33, 0)}, fromB[0]))
	if v.CurrentStopSequence != 1 || *v.Started {
		t.Fatalf("waiting at A: got seq %d started %v", v.CurrentStopSequence, *v.Started)
	}

	// By stop id alone (no sequence in the trip update).
	v = vehicle(setup(true, 1, g.STU{Stop: "C", Time: g.At(14, 50, 0)}))
	if v.CurrentStopSequence != 3 {
		t.Fatalf("by stop id: want seq 3, got %d", v.CurrentStopSequence)
	}

	// Quirk off: as the positions feed says.
	v = vehicle(setup(false, 1, fromB...))
	if v.CurrentStopSequence != 1 || v.CurrentStatus != "STOPPED_AT" || *v.Started {
		t.Fatalf("quirk off: got seq %d %q started %v", v.CurrentStopSequence, v.CurrentStatus, *v.Started)
	}
}
