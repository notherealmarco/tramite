package engine_test

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	g "git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

// A straight line L heading east (stops A0..A3 every 1000 m) and a
// circular line C (east 1000 m, north 500, west 1000, back south to where
// it started). Distances in the feed are in km, to check the unit.
const lat0, lon0 = 41.9, 12.5

func east(m float64) float64  { return lon0 + m/(111320*math.Cos(lat0*math.Pi/180)) }
func north(m float64) float64 { return lat0 + m/110540 }

func estimateFeed() map[string]string {
	var stops, shapes strings.Builder
	stops.WriteString("stop_id,stop_name,stop_lat,stop_lon\n")
	for i := range 4 {
		fmt.Fprintf(&stops, "A%d,A%d,%f,%f\n", i, i, lat0, east(float64(i*1000)))
	}
	fmt.Fprintf(&stops, "S0,S0,%f,%f\nS2,S2,%f,%f\n", lat0, east(0), north(500), east(1000))
	shapes.WriteString("shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence,shape_dist_traveled\n")
	for i := range 7 {
		fmt.Fprintf(&shapes, "line,%f,%f,%d,%g\n", lat0, east(float64(i*500)), i+1, float64(i)*0.5)
	}
	for i, p := range [][3]float64{{0, 0, 0}, {0, 1000, 1}, {500, 1000, 1.5}, {500, 0, 2.5}, {0, 0, 3}} {
		fmt.Fprintf(&shapes, "circ,%f,%f,%d,%g\n", north(p[0]), east(p[1]), i+1, p[2])
	}
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\nATAC,ATAC,https://atac.example,Europe/Rome\n",
		"stops.txt":  stops.String(),
		"shapes.txt": shapes.String(),
		"routes.txt": "route_id,agency_id,route_short_name,route_type\nL,ATAC,L,3\nC,ATAC,C,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"ALL,1,1,1,1,1,1,1,20260101,20271231\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,shape_id\n" +
			"L,ALL,L1,A3,0,line\nL,ALL,L2,A3,0,line\nC,ALL,C1,S0,0,circ\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence,shape_dist_traveled\n" +
			"L1,14:00:00,14:00:00,A0,1,0\nL1,14:03:00,14:03:00,A1,2,1\nL1,14:06:00,14:06:00,A2,3,2\nL1,14:09:00,14:09:00,A3,4,3\n" +
			"L2,14:15:00,14:15:00,A0,1,0\nL2,14:18:00,14:18:00,A1,2,1\nL2,14:21:00,14:21:00,A2,3,2\nL2,14:24:00,14:24:00,A3,4,3\n" +
			"C1,14:00:00,14:00:00,S0,1,0\nC1,14:05:00,14:05:00,S2,2,1.5\nC1,14:10:00,14:10:00,S0,3,3\n",
	}
}

type estFixture struct {
	t   *testing.T
	src *engine.Source
	now time.Time
	vps map[string]g.VP // the feed: last fix of each bus
}

func newEstFixture(t *testing.T, enabled bool) *estFixture {
	t.Helper()
	cfg, err := config.Parse([]byte(`sources: [{id: rome, static: {url: x}}]`))
	if err != nil {
		t.Fatal(err)
	}
	sc := cfg.Sources[0]
	sc.PositionEstimate.Enabled = enabled
	fx := &estFixture{t: t, now: g.At(14, 0, 0), vps: map[string]g.VP{}}
	fx.src = engine.NewSource(sc, "")
	fx.src.Now = func() time.Time { return fx.now }
	f, err := gtfs.LoadWith(g.Zip(estimateFeed()), nil, "v1", fx.src.LoadOptions())
	if err != nil {
		t.Fatal(err)
	}
	fx.src.SetStatic(f)
	return fx
}

// fix: bus label on trip, m metres east and n north of the origin, taken
// at the given seconds after 14:00; the feed comes out then too.
func (fx *estFixture) fix(label, trip string, seq uint32, sec int, m, n float64) {
	route := trip[:1]
	at := g.At(14, 0, 0).Add(time.Duration(sec) * time.Second)
	fx.vps[label] = g.VP{Label: label, Trip: trip, Route: route, Seq: seq,
		Lat: float32(north(n)), Lon: float32(east(m)), TS: at}
	if at.After(fx.now) {
		fx.now = at
	}
	vs := make([]g.VP, 0, len(fx.vps))
	for _, v := range fx.vps {
		vs = append(vs, v)
	}
	ts, parsed, err := live.ParseVehicles(g.Vehicles(fx.now, vs...))
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.src.ApplyVehicles(ts, parsed)
}

func (fx *estFixture) at(sec int) { fx.now = g.At(14, 0, 0).Add(time.Duration(sec) * time.Second) }

func (fx *estFixture) bus(label string) engine.VehicleInfo {
	fx.t.Helper()
	for _, v := range fx.src.Vehicles(engine.VehicleFilter{}) {
		if v.ID == label {
			return v
		}
	}
	fx.t.Fatalf("bus %s not served", label)
	return engine.VehicleInfo{}
}

// metres east of the origin, and north.
func where(v engine.VehicleInfo) (float64, float64) {
	return (v.Lon - lon0) * 111320 * math.Cos(lat0*math.Pi/180), (v.Lat - lat0) * 110540
}

func near(t *testing.T, what string, v engine.VehicleInfo, m, n float64) {
	t.Helper()
	x, y := where(v)
	if math.Hypot(x-m, y-n) > 5 {
		t.Fatalf("%s: at %.0f m east, %.0f m north; want %.0f, %.0f (%+v)", what, x, y, m, n, v)
	}
}

// With nothing learned yet, a bus moves on at its own speed for the age of
// its fix; the fix stays in gpsLat/gpsLon.
func TestEstimateOwnSpeed(t *testing.T) {
	fx := newEstFixture(t, true)
	fx.fix("1", "L1", 2, 0, 100, 0)
	fx.fix("1", "L1", 2, 60, 400, 0) // 5 m/s
	fx.at(100)
	v := fx.bus("1")
	if !v.Estimated || math.Abs(v.GPSLon-east(400)) > 1e-5 {
		t.Fatalf("not estimated or fix lost: %+v", v)
	}
	near(t, "40 s at 5 m/s", v, 600, 0)
	if v.Bearing < 85 || v.Bearing > 95 {
		t.Fatalf("bearing %v, want east", v.Bearing)
	}
}

// The pace of the last bus between two stops beats the bus's own speed.
func TestEstimateRecentPace(t *testing.T) {
	fx := newEstFixture(t, true)
	// Bus 1 at 10 m/s: passes A1 at 10 s and A2 at 110 s.
	for i, m := range []float64{900, 1200, 1500, 1800, 2100} {
		fx.fix("1", "L1", 3, i*30, m, 0)
	}
	// Bus 2 crawls (2 m/s) past A1; A1 to A2 took bus 1 100 s.
	fx.fix("2", "L2", 3, 900, 1050, 0)
	fx.fix("2", "L2", 3, 930, 1110, 0)
	fx.at(990)
	near(t, "60 s at bus 1's pace", fx.bus("2"), 1710, 0)
	// Past the recent window the bus's own speed is all there is.
	fx.fix("3", "L2", 3, 2400, 1050, 0)
	fx.fix("3", "L2", 3, 2430, 1110, 0)
	fx.at(2490)
	near(t, "own speed after the window", fx.bus("3"), 1230, 0)
}

// A bus at its first stop waits: shown where it is until a fix shows it
// left.
func TestEstimateWaitsAtTerminus(t *testing.T) {
	fx := newEstFixture(t, true)
	fx.fix("1", "L1", 1, 0, 0, 0)
	fx.fix("1", "L1", 1, 30, 30, 0)
	fx.at(90)
	if v := fx.bus("1"); v.Estimated {
		t.Fatalf("moved at the terminus: %+v", v)
	}
	fx.fix("1", "L1", 2, 60, 180, 0)
	fx.at(80)
	if v := fx.bus("1"); !v.Estimated {
		t.Fatalf("left the terminus but not moved: %+v", v)
	}
}

// A bus parked at the first stop where the shape loops back past it: its
// GPS wanders onto the end of the loop, but it is still waiting (Rome's 64
// at Termini looked 161 m down the route).
func TestEstimateParkedWhereTheShapeLoops(t *testing.T) {
	fx := newEstFixture(t, true)
	fx.fix("1", "C1", 1, 0, 0, 0)
	fx.fix("1", "C1", 1, 30, -15, 10) // nearer the loop's last leg than its first
	fx.at(60)
	if v := fx.bus("1"); v.Estimated {
		t.Fatalf("parked bus moved: %+v", v)
	}
	// Leaving: moved from the start, not from the end of the loop.
	fx.fix("1", "C1", 2, 60, 150, 0)
	fx.fix("1", "C1", 2, 90, 300, 0)
	fx.at(110)
	near(t, "left", fx.bus("1"), 400, 0)
}

// A fix away from the route is shown as it is.
func TestEstimateOffRoute(t *testing.T) {
	fx := newEstFixture(t, true)
	fx.fix("1", "L1", 2, 0, 300, 0)
	fx.fix("1", "L1", 2, 30, 500, 200)
	fx.at(60)
	v := fx.bus("1")
	near(t, "off route", v, 500, 200)
	if v.Estimated {
		t.Fatalf("off route but estimated: %+v", v)
	}
	// Back on the route: moved again.
	fx.fix("1", "L1", 2, 60, 700, 0)
	fx.at(70)
	if !fx.bus("1").Estimated {
		t.Fatal("back on the route but not moved")
	}
}

// On a circular line the first stop and the last are the same place: a bus
// leaving is at the start, not at the end.
func TestEstimateCircularLine(t *testing.T) {
	fx := newEstFixture(t, true)
	fx.fix("1", "C1", 1, 0, 0, 0)
	fx.fix("1", "C1", 2, 60, 300, 0)
	fx.at(100)
	near(t, "circular line", fx.bus("1"), 500, 0)
	// Around the corner: 1100 m in 180 s, then 20 s more.
	fx.fix("1", "C1", 2, 180, 1000, 100)
	fx.at(200)
	near(t, "after the corner", fx.bus("1"), 1000, 222)
}

// Off by default: buses are where the feed says.
func TestEstimateOff(t *testing.T) {
	fx := newEstFixture(t, false)
	fx.fix("1", "L1", 2, 0, 100, 0)
	fx.fix("1", "L1", 2, 60, 400, 0)
	fx.at(100)
	v := fx.bus("1")
	if v.Estimated || v.GPSLat != 0 {
		t.Fatalf("estimated while off: %+v", v)
	}
	near(t, "off", v, 400, 0)
}

// A board's rows carry no position, the whole trip and the trip's row at a
// stop carry the moved bus.
func TestEstimateOnBoard(t *testing.T) {
	fx := newEstFixture(t, true)
	fx.fix("1", "L1", 2, 0, 100, 0)
	fx.fix("1", "L1", 2, 60, 400, 0)
	fx.at(100)
	b, err := fx.src.Departures("A2", engine.BoardQuery{N: 10, Window: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, d := range b.StopTimes {
		if d.GTFSTripID == "L1" {
			v := d.Vehicle
			if v == nil || v.ID != "1" || v.Started == nil || v.Lat != 0 || v.Lon != 0 || v.Bearing != 0 ||
				!v.Timestamp.IsZero() || v.Estimated || v.GPSLat != 0 || v.GPSLon != 0 {
				t.Fatalf("board row's bus: %+v", v)
			}
			id = d.TripID
		}
	}
	if id == "" {
		t.Fatal("L1 not on the board")
	}
	tv, err := fx.src.Trip(id, "", "")
	if err != nil || tv.Vehicle == nil || !tv.Vehicle.Estimated || math.Abs(tv.Vehicle.Lon-east(600)) > 1e-4 {
		t.Fatalf("trip's bus: %+v %v", tv, err)
	}
	at, err := fx.src.TripAt("A2", id, "")
	if err != nil || len(at.StopTimes) != 1 || at.StopTimes[0].Vehicle == nil || !at.StopTimes[0].Vehicle.Estimated {
		t.Fatalf("trip's row at A2: %+v %v", at, err)
	}
}

// With a dwell the stop-to-stop time stays the same: the bus drives faster
// and stands at the stop. Learned per stop, a stop where buses were seen
// standing long gets a longer dwell (drawn towards the configured one while
// it has few passages).
func TestEstimateDwell(t *testing.T) {
	setup := func(pe string) *estFixture {
		fx := newEstFixture(t, true)
		cfg, err := config.Parse([]byte(`sources: [{id: rome, static: {url: x}, position_estimate: ` + pe + `}]`))
		if err != nil {
			t.Fatal(err)
		}
		fx.src.Cfg.PositionEstimate = cfg.Sources[0].PositionEstimate
		// Bus 1 at 10 m/s: A1 to A2 takes 100 s. Its fixes are all over
		// 30 m from a stop and not 60-100 m from one: nothing for the dwell.
		for i, m := range []float64{850, 1150, 1450, 1750, 2050} {
			fx.fix("1", "L1", 2, i*30, m, 0)
		}
		return fx
	}
	// A fixed 20 s: 1000 m in 80 s, 12.5 m/s.
	fx := setup(`{enabled: true, dwell: 20s}`)
	fx.fix("2", "L2", 3, 900, 1050, 0)
	fx.fix("2", "L2", 3, 930, 1110, 0)
	fx.at(990)
	near(t, "60 s at 12.5 m/s", fx.bus("2"), 1860, 0)
	fx.at(1010) // reached A2 after 71 s: standing there
	near(t, "standing at A2", fx.bus("2"), 2000, 0)

	// Learned: buses 1 and 3 passed A2; bus 3 was seen 40 s at it and 10 s
	// in the stretches around it: (40 - 10*60/80) / 2 = 16.25 s a passage.
	// Two passages, 5 to go by: 2/7 of it and 5/7 of the configured 10 s,
	// 11.79 s.
	fx = setup(`{enabled: true, dwell: 10s, dwell_per_stop: true, dwell_prior_passages: 5}`)
	for _, f := range []struct{ sec, m int }{{600, 1920}, {610, 2000}, {640, 2000}, {650, 2080}} {
		fx.fix("3", "L1", 4, f.sec, float64(f.m), 0)
	}
	fx.fix("2", "L2", 3, 900, 1050, 0)
	fx.fix("2", "L2", 3, 930, 1110, 0)
	fx.at(990)
	dw := 16.25*2/7 + 10.0*5/7
	near(t, "60 s with A2's learned dwell", fx.bus("2"), 1110+60*1000/(100-dw), 0)
}
