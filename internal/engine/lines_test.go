package engine_test

import (
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	g "git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

// lineSource loads net into a source "tos" (prefix it-Toscana-AT), with
// lines scoped or not; the clock at 14:30 on 2026-11-13.
func lineSource(t *testing.T, net g.Net, scoped bool) *engine.Source {
	t.Helper()
	cfg, err := config.Parse([]byte(`sources: [{id: tos, transitous_feed_id: it-Toscana-AT, static: {url: x}}]`))
	if err != nil {
		t.Fatal(err)
	}
	sc := cfg.Sources[0]
	sc.LineScope.Enabled = scoped
	src := engine.NewSource(sc, "")
	now := g.At(14, 30, 0)
	src.Now = func() time.Time { return now }
	f, err := gtfs.LoadWith(net.Zip(), nil, "v1", src.LoadOptions())
	if err != nil {
		t.Fatal(err)
	}
	src.SetStatic(f)
	return src
}

// stopsAlong: n stops "<p>1".."<p>n", every 400 m east from (e, north).
func stopsAlong(p string, n int, e, north float64) []g.NetStop {
	var out []g.NetStop
	for i := range n {
		out = append(out, g.NetStop{ID: p + string(rune('1'+i)), East: e + 400*float64(i), North: north})
	}
	return out
}

func ids(p string, from, to int) []string {
	var out []string
	if from <= to {
		for i := from; i <= to; i++ {
			out = append(out, p+string(rune('0'+i)))
		}
	} else {
		for i := from; i >= to; i-- {
			out = append(out, p+string(rune('0'+i)))
		}
	}
	return out
}

func lineIDs(ls []engine.LineInfo) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.LineID)
	}
	sort.Strings(out)
	return out
}

// Pisa's 5 and Florence's 5 (two agencies, 60 km apart).
func twoTowns() g.Net {
	net := g.Net{Lat: 43.70, Lon: 10.40}
	net.Stops = append(stopsAlong("p", 4, 0, 0), stopsAlong("f", 4, 60000, 5000)...)
	net.Routes = []g.NetRoute{
		{ID: "P5", Agency: "UPI", Name: "5", Type: 3, Trips: []g.NetTrip{
			{ID: "p-out", Stops: ids("p", 1, 4), Start: "14:20:00", Dir: 0},
			{ID: "p-in", Stops: ids("p", 4, 1), Start: "14:50:00", Dir: 1}}},
		{ID: "F5", Agency: "UFI", Name: "5", Type: 3, Trips: []g.NetTrip{
			{ID: "f-out", Stops: ids("f", 1, 4), Start: "14:20:00", Dir: 0},
			{ID: "f-in", Stops: ids("f", 4, 1), Start: "14:50:00", Dir: 1}}},
	}
	return net
}

func TestLinesSplitByTown(t *testing.T) {
	net := twoTowns()
	src := lineSource(t, net, true)
	lat, lon := net.Point(400, 0) // at a stop in Pisa
	near := src.LinesNear("5", lat, lon, 5000)
	if got := lineIDs(near); !slices.Equal(got, []string{"it-Toscana-AT_5@P5"}) {
		t.Fatalf("lines near Pisa: %v", got)
	}
	if d := *near[0].Distance; d > 1 {
		t.Errorf("distance to the stop at the point: %.0f m", d)
	}
	if got := lineIDs(src.LinesNear("5", lat, lon, 80000)); !slices.Equal(got, []string{"it-Toscana-AT_5@F5", "it-Toscana-AT_5@P5"}) {
		t.Errorf("lines within 80 km: %v", got)
	}

	// Buses: a scoped id is that line's, the number every 5.
	pLat, pLon := net.Point(400, 0)
	fLat, fLon := net.Point(60400, 5000)
	ts, vs, err := live.ParseVehicles(g.Vehicles(g.At(14, 30, 0),
		g.VP{Label: "bp", Trip: "p-out", Route: "P5", Seq: 2, Lat: float32(pLat), Lon: float32(pLon)},
		g.VP{Label: "bf", Trip: "f-out", Route: "F5", Seq: 2, Lat: float32(fLat), Lon: float32(fLon)}))
	if err != nil {
		t.Fatal(err)
	}
	src.ApplyVehicles(ts, vs)
	busIDs := func(line string) []string {
		var out []string
		for _, v := range src.Vehicles(engine.VehicleFilter{Line: line}) {
			out = append(out, v.ID)
		}
		sort.Strings(out)
		return out
	}
	if got := busIDs("it-Toscana-AT_5@P5"); !slices.Equal(got, []string{"bp"}) {
		t.Errorf("Pisa's 5: %v", got)
	}
	if got := busIDs("it-Toscana-AT_5"); !slices.Equal(got, []string{"bf", "bp"}) {
		t.Errorf("every 5: %v", got)
	}
	if got := busIDs("it-Toscana-AT_5@NOPE"); len(got) != 0 {
		t.Errorf("an unknown line: %v", got)
	}
	for _, v := range src.Vehicles(engine.VehicleFilter{}) {
		want := map[string][2]string{"bp": {"it-Toscana-AT_5@P5", "it-Toscana-AT_p4"}, "bf": {"it-Toscana-AT_5@F5", "it-Toscana-AT_f4"}}[v.ID]
		if v.LineID != want[0] || v.DestinationID != want[1] {
			t.Errorf("bus %s: line %q destination %q, want %v", v.ID, v.LineID, v.DestinationID, want)
		}
	}

	// Off: one line, as before.
	off := lineSource(t, net, false)
	if got := lineIDs(off.LinesNear("5", lat, lon, 80000)); !slices.Equal(got, []string{"it-Toscana-AT_5"}) {
		t.Errorf("unscoped: %v", got)
	}
}

func TestLinesSameAgency(t *testing.T) {
	net := g.Net{Lat: 39.30, Lon: 16.25}
	// Way out on one street, way back on another 300 m north, as two routes
	// (Calabria's "A" and "R"), the back's ends 700 m from the out's.
	net.Stops = append(append(stopsAlong("a", 5, 0, 0), stopsAlong("r", 5, 700, 300)...),
		stopsAlong("x", 3, 20000, 0)...) // another town, 20 km east
	net.Routes = []g.NetRoute{
		{ID: "A", Agency: "33", Name: "138 I", Type: 3, Trips: []g.NetTrip{{ID: "a1", Stops: ids("a", 1, 5), Start: "14:00:00", Dir: -1}}},
		{ID: "R", Agency: "33", Name: "138 I", Type: 3, Trips: []g.NetTrip{{ID: "r1", Stops: ids("r", 5, 1), Start: "15:00:00", Dir: -1}}},
		{ID: "X", Agency: "33", Name: "138 I", Type: 3, Trips: []g.NetTrip{{ID: "x1", Stops: ids("x", 1, 3), Start: "15:00:00", Dir: -1}}},
	}
	src := lineSource(t, net, true)
	lat, lon := net.Point(0, 0)
	got := lineIDs(src.LinesNear("138 i", lat, lon, 50000))
	if !slices.Equal(got, []string{"it-Toscana-AT_138 I@A", "it-Toscana-AT_138 I@X"}) {
		t.Fatalf("lines: %v", got)
	}
	l, err := src.Line("it-Toscana-AT_138 I@R") // any of its routes names it
	if err != nil {
		t.Fatal(err)
	}
	if l.LineID != "it-Toscana-AT_138 I@A" || len(l.Destinations) != 2 {
		t.Errorf("way out and back as one line: %+v", l)
	}
}

func TestLinesSharedByOperators(t *testing.T) {
	net := g.Net{Lat: 44.39, Lon: 7.55}
	net.Stops = append(append(stopsAlong("s", 9, 0, 0), stopsAlong("t", 4, 2400, 2000)...),
		stopsAlong("u", 8, 0, -3000)...)
	tStops := append(ids("s", 1, 6), ids("t", 1, 4)...) // 6 of its 10 stops on S: 60%
	uStops := append(ids("s", 1, 2), ids("u", 1, 8)...) // 2 of 10: 20%
	net.Routes = []g.NetRoute{
		{ID: "S", Agency: "202", Name: "7", Type: 3, Trips: []g.NetTrip{{ID: "s1", Stops: ids("s", 1, 9), Start: "14:00:00", Dir: 0}}},
		{ID: "T", Agency: "38", Name: "7", Type: 3, Trips: []g.NetTrip{{ID: "t1", Stops: tStops, Start: "14:10:00", Dir: 0}}},
		{ID: "U", Agency: "45", Name: "7", Type: 3, Trips: []g.NetTrip{{ID: "u1", Stops: uStops, Start: "14:10:00", Dir: 0}}},
	}
	src := lineSource(t, net, true)
	lat, lon := net.Point(0, 0)
	if got := lineIDs(src.LinesNear("7", lat, lon, 50000)); !slices.Equal(got, []string{"it-Toscana-AT_7@S", "it-Toscana-AT_7@U"}) {
		t.Fatalf("lines: %v", got)
	}
}

func TestLineDestinations(t *testing.T) {
	net := g.Net{Lat: 45.44, Lon: 12.30}
	// a1..a6 a straight road; a short run ends at a4; a branch leaves at a2
	// for b1, b2 (north); a few runs end at a6x, 100 m past a6.
	net.Stops = append(append(stopsAlong("a", 6, 0, 0), stopsAlong("b", 2, 1200, 1500)...),
		g.NetStop{ID: "a6x", East: 2100, North: 0})
	trip := func(id string, stops []string, shape string) g.NetTrip {
		return g.NetTrip{ID: id, Stops: stops, Start: "14:00:00", Dir: 0, Shape: shape}
	}
	later := func(tr g.NetTrip) g.NetTrip { tr.Start = "14:40:00"; return tr }
	var trips []g.NetTrip
	for i := range 6 {
		trips = append(trips, trip("long"+string(rune('a'+i)), ids("a", 1, 6), "SH-LONG"),
			trip("back"+string(rune('a'+i)), ids("a", 6, 1), ""))
	}
	trips = append(trips, later(trip("short1", ids("a", 1, 4), "")), trip("short2", ids("a", 1, 4), ""),
		trip("fork1", append(ids("a", 1, 2), "b1", "b2"), ""),
		trip("x1", append(ids("a", 1, 6), "a6x"), ""))
	net.Routes = []g.NetRoute{{ID: "53", Agency: "ACTV", Name: "53E", Type: 3, Trips: trips}}
	net.Shapes = map[string][][2]float64{"SH-LONG": {{0, 0}, {500, 1}, {1000, 0}, {1500, 1}, {2000, 0}, {2000, 300}}}
	src := lineSource(t, net, true)
	l, err := src.Line("it-Toscana-AT_53E")
	if err != nil {
		t.Fatal(err)
	}
	p := func(s string) string { return "it-Toscana-AT_" + s }
	var got []string
	for _, d := range l.Destinations {
		got = append(got, strings.TrimPrefix(d.ID, "it-Toscana-AT_"))
	}
	// a6 (6 + the 1 ending at a6x, 100 m on), a1 (6), a4 (2), b2 (1).
	if !slices.Equal(got, []string{"a6", "a1", "a4", "b2"}) {
		t.Fatalf("destinations: %v", got)
	}
	byID := map[string]engine.DestinationInfo{}
	for _, d := range l.Destinations {
		byID[d.ID] = d
	}
	if a := byID[p("a6")].Along; !slices.Equal(a, []string{p("a4")}) {
		t.Errorf("along a6: %v (the short run, not the branch or the way back)", a)
	}
	if a := byID[p("a4")].Along; !slices.Equal(a, []string{p("a6")}) {
		t.Errorf("along a4: %v", a)
	}
	if s := byID[p("a6")]; s.Share != 7.0/16 || s.ShapeID != p("SH-LONG") || len(s.Stops) != 6 || s.Stops[0].StopID != p("a1") {
		t.Errorf("a6: share %v shape %q stops %v", s.Share, s.ShapeID, s.Stops)
	}
	if byID[p("b2")].Along != nil {
		t.Errorf("the branch is along nothing: %v", byID[p("b2")].Along)
	}

	// The shape, simplified: the zigzag of 1 m is gone, the corner stays.
	enc, ok := src.Path(p("SH-LONG"))
	if !ok {
		t.Fatal("no path")
	}
	if pts := decode(enc); len(pts) != 3 {
		t.Errorf("simplified path: %d points %v", len(pts), pts)
	}
	if _, ok := src.Path(p("NOPE")); ok {
		t.Error("an unknown shape")
	}

	// A trip and a board row carry their line and destination.
	tv, err := src.Trip("20261113_14:40_it-Toscana-AT_short1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tv.LineID != p("53E") || tv.DestinationID != p("a4") || tv.ShapeID != "" {
		t.Errorf("trip: line %q destination %q shape %q", tv.LineID, tv.DestinationID, tv.ShapeID)
	}
	if tv, _ := src.Trip("20261113_14:00_it-Toscana-AT_longa", "", ""); tv == nil || tv.ShapeID != p("SH-LONG") {
		t.Errorf("trip with a shape: %+v", tv)
	}
	b, err := src.Departures(p("a3"), engine.BoardQuery{N: 50, Window: 3 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range b.StopTimes {
		if d.GTFSTripID == "short1" {
			found = true
			if d.LineID != p("53E") || d.DestinationID != p("a4") {
				t.Errorf("board row: line %q destination %q", d.LineID, d.DestinationID)
			}
		}
	}
	if !found {
		t.Errorf("short1 not on the board: %+v", b.StopTimes)
	}
}

// A trip id of another timetable version, matched by run: the line's
// number counts, scoped or not.
func TestRunMatchWithScopedLine(t *testing.T) {
	src := lineSource(t, twoTowns(), true)
	for _, line := range []string{"it-Toscana-AT_5", "it-Toscana-AT_5@P5", "it-Toscana-AT_5@F5"} {
		tv, err := src.Trip("20261113_14:20_it-Toscana-AT_old", line, "it-Toscana-AT_p2")
		if err != nil || tv.GTFSTripID != "p-out" {
			t.Errorf("%s: %+v %v", line, tv, err)
		}
	}
}

// decode reads an encoded polyline of precision 6.
func decode(s string) [][2]float64 {
	var out [][2]float64
	var lat, lon int
	i := 0
	next := func() int {
		v, shift := 0, 0
		for {
			b := int(s[i]) - 63
			i++
			v |= (b & 0x1f) << shift
			shift += 5
			if b < 0x20 {
				break
			}
		}
		if v&1 != 0 {
			return ^(v >> 1)
		}
		return v >> 1
	}
	for i < len(s) {
		lat += next()
		lon += next()
		out = append(out, [2]float64{float64(lat) / 1e6, float64(lon) / 1e6})
	}
	return out
}
