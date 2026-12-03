package engine_test

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	g "git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
)

// query is stop's board for q, as GTFS trip ids (and the stop sequence for
// trips listed twice).
func (fx *fixture) query(stop string, q engine.BoardQuery) ([]string, []engine.StopTime) {
	fx.t.Helper()
	b, err := fx.src.Departures(stop, q)
	if err != nil {
		fx.t.Fatal(err)
	}
	ids := []string{}
	for _, d := range b.StopTimes {
		ids = append(ids, d.GTFSTripID)
	}
	return ids, b.StopTimes
}

// twoLines: Line60 plus line 85 A->B->C (x85; n85 lets nobody off at B),
// trip m60 of line 60 A->B only, and a loop line L calling at A and B twice.
func (fx *fixture) twoLines() {
	fx.t.Helper()
	files := maps.Clone(g.Line60)
	files["routes.txt"] += "85,ATAC,85,3,\nL,ATAC,L,3,\n"
	files["trips.txt"] += "85,ALL,x85,P.ZA VENEZIA,,0\n85,ALL,n85,P.ZA VENEZIA,,0\n60,ALL,m60,MIDDLE,,0\nL,ALL,loop,CIRCOLARE,,0\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence,pickup_type,drop_off_type\n" +
		"out1,14:33:00,14:33:00,A,1,0,0\nout1,14:40:00,14:40:00,B,2,0,0\nout1,14:50:00,14:50:00,C,3,0,0\n" +
		"out2,14:49:00,14:49:00,A,1,0,0\nout2,14:56:00,14:56:00,B,2,0,0\nout2,15:06:00,15:06:00,C,3,0,0\n" +
		"out3,15:05:00,15:05:00,A,1,0,0\nout3,15:12:00,15:12:00,B,2,0,0\nout3,15:22:00,15:22:00,C,3,0,0\n" +
		"in1,14:05:00,14:05:00,C,1,0,0\nin1,14:15:00,14:15:00,B,2,0,0\nin1,14:25:00,14:25:00,A,3,0,0\n" +
		"in2,14:20:00,14:20:00,C,1,0,0\nin2,14:30:00,14:30:00,B,2,0,0\nin2,14:40:00,14:40:00,A,3,0,0\n" +
		"x85,14:36:00,14:36:00,A,1,0,0\nx85,14:45:00,14:45:00,B,2,0,0\nx85,14:55:00,14:55:00,C,3,0,0\n" +
		"n85,14:38:00,14:38:00,A,1,0,0\nn85,14:47:00,14:47:00,B,2,0,1\nn85,14:57:00,14:57:00,C,3,0,0\n" +
		"m60,14:31:00,14:31:00,A,1,0,0\nm60,14:38:00,14:38:00,B,2,0,0\n" +
		"loop,15:30:00,15:30:00,A,1,0,0\nloop,15:35:00,15:35:00,B,2,0,0\nloop,15:40:00,15:40:00,A,3,0,0\n" +
		"loop,15:45:00,15:45:00,B,4,0,0\nloop,15:50:00,15:50:00,C,5,0,0\n"
	f, err := gtfs.Load(g.Zip(files), nil, "v2")
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.src.SetStatic(f)
}

// lines= keeps the rows of those lines only, case ignored.
func TestBoardLines(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.twoLines()
	for _, c := range []struct {
		lines []string
		want  []string
	}{
		{nil, []string{"m60", "out1", "x85", "n85", "in2", "out2"}},
		{[]string{"85"}, []string{"x85", "n85"}},
		{[]string{"60", "l"}, []string{"m60", "out1", "in2", "out2"}},
		{[]string{"99"}, []string{}},
	} {
		got, _ := fx.query("A", engine.BoardQuery{Window: 30 * time.Minute, Lines: c.lines})
		if !slices.Equal(got, c.want) {
			t.Errorf("lines %v: got %v, want %v", c.lines, got, c.want)
		}
	}
}

// to= keeps the trips that call at B after A and let you off there, each
// with its arrival at B; arrival-only rows at A never match. Loop lines: the
// first visit after the row's own.
func TestBoardTo(t *testing.T) {
	fx := newFixture(t, false, false)
	fx.twoLines()
	at := func(h, m int) time.Time { return g.At(h, m, 0) }

	got, rows := fx.query("A", engine.BoardQuery{Window: 2 * time.Hour, To: "it-Lazio-Rome_B"})
	want := []string{"m60", "out1", "x85", "out2", "out3", "loop", "loop"}
	if !slices.Equal(got, want) {
		t.Fatalf("A to B: got %v, want %v", got, want)
	}
	for i, arr := range []time.Time{at(14, 38), at(14, 40), at(14, 45), at(14, 56), at(15, 12), at(15, 35), at(15, 45)} {
		d := rows[i]
		if d.To == nil || !d.To.Arrival.Equal(arr) || !d.To.ScheduledArrival.Equal(arr) {
			t.Fatalf("%s at A seq %d: to %+v, want %s", d.GTFSTripID, d.StopSequence, d.To, arr)
		}
	}
	// The other way: in2 (at B now) to A; the loop's second visit of B
	// does not reach A again.
	got, rows = fx.query("B", engine.BoardQuery{Window: 2 * time.Hour, To: "it-Lazio-Rome_A"})
	if !slices.Equal(got, []string{"in2", "loop"}) || rows[1].StopSequence != 2 || !rows[1].To.Arrival.Equal(at(15, 40)) {
		t.Fatalf("B to A: got %v %+v", got, rows)
	}
	// Without to=, no "to".
	if _, rows := fx.query("A", engine.BoardQuery{Window: time.Hour}); rows[0].To != nil {
		t.Fatalf("to without to=: %+v", rows[0].To)
	}

	// Live: out1 2 min late at A is 2 min late at B; out2 skips B.
	fx.tripUpdates(
		g.TU{Trip: "out1", Updates: []g.STU{{Seq: 1, Stop: "A", Time: at(14, 35)}}},
		g.TU{Trip: "out2", Updates: []g.STU{{Seq: 1, Stop: "A", Time: at(14, 49)}, {Seq: 2, Stop: "B", Skipped: true}}},
	)
	got, rows = fx.query("A", engine.BoardQuery{Window: 30 * time.Minute, To: "it-Lazio-Rome_B", Lines: []string{"60"}})
	if !slices.Equal(got, []string{"m60", "out1"}) {
		t.Fatalf("A to B, out2 skipping B: %v", got)
	}
	if d := rows[1]; !d.To.Arrival.Equal(at(14, 42)) || !d.To.ScheduledArrival.Equal(at(14, 40)) || !d.RealTime {
		t.Fatalf("out1 to B: %+v %+v", d, d.To)
	}
	if got, _ := fx.query("A", engine.BoardQuery{Window: 30 * time.Minute, To: "it-Lazio-Rome_C", Lines: []string{"60"}}); !slices.Equal(got, []string{"out1", "out2"}) {
		t.Fatalf("A to C: %v", got)
	}

	for _, to := range []string{"it-Lazio-Rome_Z", "other_B"} {
		if _, err := fx.src.Departures("A", engine.BoardQuery{Window: time.Hour, To: to}); !errors.Is(err, engine.ErrBadParam) {
			t.Errorf("to=%s: want ErrBadParam, got %v", to, err)
		}
	}
}

// An inferred departure's delay carries on to the "to" stop even when that
// is past inference's max_wait (as in the trip view).
func TestBoardToInferred(t *testing.T) {
	fx := newFixture(t, true, true)
	fx.now = g.At(14, 40, 0)
	fx.tripUpdates(g.TU{Trip: "in2", Vehicle: "3429", Updates: []g.STU{{Seq: 3, Stop: "A", Time: g.At(14, 58, 0)}}})
	fx.vehicles(g.VP{Label: "3429", Trip: "in2", Route: "60", Dir: 1, Seq: 2, Status: transit})
	fx.src.Cfg.Quirks.Inference.MaxWait.Duration = 25 * time.Minute
	_, rows := fx.query("A", engine.BoardQuery{Window: time.Hour, To: "it-Lazio-Rome_C"})
	for _, d := range rows {
		if d.GTFSTripID == "out2" { // 14:49 at A, 15:06 at C, both +12
			if d.DepartureTimestampReason != engine.ReasonInferred || !d.Departure.Equal(g.At(15, 1, 0)) || !d.To.Arrival.Equal(g.At(15, 18, 0)) {
				t.Fatalf("out2: %s %s to %s", d.DepartureTimestampReason, d.Departure.In(g.Rome), d.To.Arrival.In(g.Rome))
			}
			return
		}
	}
	t.Fatal("out2 not on the board")
}

// from= starts the board later: rows at the stop before it are left out,
// the window counts from it. At most MaxWindow ahead.
func TestBoardFrom(t *testing.T) {
	fx := newFixture(t, false, false)
	for _, c := range []struct {
		from   time.Time
		window time.Duration
		want   []string
	}{
		{time.Time{}, 15 * time.Minute, []string{"out1", "in2"}},
		{g.At(14, 30, 0), 15 * time.Minute, []string{"out1", "in2"}},
		{g.At(14, 45, 0), 10 * time.Minute, []string{"out2"}},
		{g.At(14, 45, 0), 30 * time.Minute, []string{"out2", "out3"}},
		{g.At(14, 0, 0), 40 * time.Minute, []string{"out1"}}, // in2 at 14:40 is the window's end
	} {
		if got, _ := fx.query("A", engine.BoardQuery{From: c.from, Window: c.window}); !slices.Equal(got, c.want) {
			t.Errorf("from %s window %s: got %v, want %v", c.from.In(g.Rome), c.window, got, c.want)
		}
	}
	if _, err := fx.src.Departures("A", engine.BoardQuery{From: fx.now.Add(25 * time.Hour), Window: time.Hour}); !errors.Is(err, engine.ErrBadParam) {
		t.Fatalf("from 25 h ahead: want ErrBadParam, got %v", err)
	}

	// A bus waiting at the terminus, its forecast a little in the past:
	// listed from now, not from later.
	fx.now = g.At(14, 44, 57)
	fx.tripUpdates(g.TU{Trip: "out1", Vehicle: "5039", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(14, 44, 0)}}})
	fx.vehicles(g.VP{Label: "5039", Trip: "out1", Route: "60", Seq: 1, Status: stopped, Lat: 41.9, Lon: 12.5})
	if got, _ := fx.query("A", engine.BoardQuery{From: fx.now, Window: 10 * time.Minute}); !slices.Equal(got, []string{"out1", "out2"}) {
		t.Fatalf("waiting bus, from now: %v", got)
	}
	if got, _ := fx.query("A", engine.BoardQuery{From: g.At(14, 46, 0), Window: 10 * time.Minute}); !slices.Equal(got, []string{"out2"}) {
		t.Fatalf("waiting bus, from 14:46: %v", got)
	}
}

// perLine=N: past the window each line gets rows until it has N (only rows
// that can be taken count and are added; none made up).
func TestBoardPerLine(t *testing.T) {
	fx := newFixture(t, false, false)
	for _, c := range []struct {
		window  time.Duration
		perLine int
		n       int
		want    []string
	}{
		{time.Minute, 0, 0, []string{}},
		{time.Minute, 2, 0, []string{"out1", "out2"}}, // in2's arrival (14:40) is no departure
		{5 * time.Minute, 2, 0, []string{"out1", "out2"}},
		{30 * time.Minute, 2, 0, []string{"out1", "in2", "out2"}}, // already 2: as without
		{time.Minute, 5, 0, []string{"out1", "out2", "out3"}},     // there are only 3
		{time.Minute, 2, 1, []string{"out1"}},                     // n cuts the final list
	} {
		got, _ := fx.query("A", engine.BoardQuery{Window: c.window, PerLine: c.perLine, N: c.n})
		if !slices.Equal(got, c.want) {
			t.Errorf("window %s perLine %d n %d: got %v, want %v", c.window, c.perLine, c.n, got, c.want)
		}
	}
	// Per line and headsign: at B in2 (towards A, now) fills its own.
	if got, _ := fx.query("B", engine.BoardQuery{Window: time.Minute, PerLine: 1}); !slices.Equal(got, []string{"in2", "out1"}) {
		t.Fatalf("B perLine 1: %v", got)
	}

	// out1 late past the window counts; out2 skipping A doesn't.
	fx.tripUpdates(
		g.TU{Trip: "out1", Updates: []g.STU{{Seq: 1, Stop: "A", Time: g.At(14, 40, 0)}}},
		g.TU{Trip: "out2", Updates: []g.STU{{Seq: 1, Stop: "A", Skipped: true}}},
	)
	if got, _ := fx.query("A", engine.BoardQuery{Window: 5 * time.Minute, PerLine: 1}); !slices.Equal(got, []string{"out1"}) {
		t.Fatalf("late out1, perLine 1: %v", got)
	}
	if got, _ := fx.query("A", engine.BoardQuery{Window: 5 * time.Minute, PerLine: 2}); !slices.Equal(got, []string{"out1", "out3"}) {
		t.Fatalf("out2 skipping A, perLine 2: %v", got)
	}

	// With to=, a line is its short name whatever the headsign: m60
	// (towards B) and out1 make 60's two.
	fx.twoLines()
	if got, _ := fx.query("A", engine.BoardQuery{Window: 2 * time.Minute, PerLine: 2, To: "it-Lazio-Rome_B", Lines: []string{"60"}}); !slices.Equal(got, []string{"m60", "out1"}) {
		t.Fatalf("to B, perLine 2: %v", got)
	}
}
