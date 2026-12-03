package engine_test

import (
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

// Two networks in one feed, as BusOne serves TPER: Bologna ("b") and
// Ferrara ("f"), stop ids with the network's letter, variants as lines.
var bundled = map[string]string{
	"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
		"b,TPER Bologna,https://x,Europe/Rome\nf,TPER Ferrara,https://x,Europe/Rome\n",
	"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
		"b1,UNO,44.49,11.34\nb2,DUE,44.50,11.35\nb3,TRE,44.51,11.36\n" +
		"f1,UNO FE,44.83,11.61\nf2,DUE FE,44.84,11.62\n",
	"routes.txt": "route_id,agency_id,route_short_name,route_type\n" +
		"r1,b,11A,3\nr2,b,11B,3\nr3,b,110,3\nr4,f,11,3\n",
	"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
		"ALL,1,1,1,1,1,1,1,20260101,20271231\n",
	"trips.txt": "route_id,service_id,trip_id,trip_headsign,trip_short_name,direction_id\n" +
		"r1,ALL,ta,TRE,,0\nr2,ALL,tb,UNO,,1\nr3,ALL,tc,TRE,,0\nr4,ALL,tf,DUE FE,,0\n",
	"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"ta,14:33:00,14:33:00,b1,1\nta,14:40:00,14:40:00,b2,2\nta,14:50:00,14:50:00,b3,3\n" +
		"tb,14:35:00,14:35:00,b3,1\ntb,14:45:00,14:45:00,b2,2\ntb,14:55:00,14:55:00,b1,3\n" +
		"tc,14:36:00,14:36:00,b1,1\ntc,14:46:00,14:46:00,b3,2\n" +
		"tf,14:33:00,14:33:00,f1,1\ntf,14:43:00,14:43:00,f2,2\n",
}

const bo = "it-Emilia-Romagna-TPER-Bologna"

func reshapedSource(t *testing.T) (*engine.Source, time.Time) {
	t.Helper()
	cfg, err := config.Parse([]byte(`
sources:
  - id: tper-bo
    transitous_feed_id: ` + bo + `
    static: {url: x}
    agency: b
    stop_ids: {match: "^b(.+)$", replace: "$1"}
    line_variants: {match: "^([0-9]+)[A-Z/]$", replace: "$1"}
`))
	if err != nil {
		t.Fatal(err)
	}
	now := g.At(14, 30, 0)
	src := engine.NewSource(cfg.Sources[0], "")
	src.Now = func() time.Time { return now }
	f, err := gtfs.LoadWith(g.Zip(bundled), nil, "v1", src.LoadOptions())
	if err != nil {
		t.Fatal(err)
	}
	src.SetStatic(f)
	return src, now
}

func TestReshapedTimetable(t *testing.T) {
	src, _ := reshapedSource(t)
	b, err := src.Departures(bo+"_1", engine.BoardQuery{N: 10, Window: 3 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]engine.StopTime{}
	for _, d := range b.StopTimes {
		got[d.GTFSTripID] = d
	}
	if a := got["ta"]; a.RouteShortName != "11" || a.TripShortName != "11A" {
		t.Errorf("variant: line %q trip %q, want 11 / 11A", a.RouteShortName, a.TripShortName)
	}
	if c := got["tc"]; c.RouteShortName != "110" || c.TripShortName != "" {
		t.Errorf("line 110 must stay 110: %q / %q", c.RouteShortName, c.TripShortName)
	}
	if b.Stop.StopID != bo+"_1" {
		t.Errorf("stop id served as %q", b.Stop.StopID)
	}
	for _, id := range []string{bo + "_b1", bo + "_f1", bo + "_1x"} {
		if _, err := src.Departures(id, engine.BoardQuery{N: 10, Window: time.Hour}); err == nil {
			t.Errorf("%s: found, want unknown (raw id or Ferrara's)", id)
		}
	}
	// A Transitous trip id (another timetable) found by run, its line "11"
	// covering the variant.
	tv, err := src.Trip("20261113_14:33_"+bo+"_1815_999", bo+"_11", bo+"_1")
	if err != nil || tv.GTFSTripID != "ta" {
		t.Fatalf("run match: %+v %v", tv, err)
	}
}

func TestReshapedRealtime(t *testing.T) {
	src, now := reshapedSource(t)
	raw := g.TripUpdates(now,
		g.TU{Trip: "ta", Vehicle: "5581", Updates: []g.STU{{Seq: 2, Stop: "b2", Time: g.At(14, 43, 0)}}},
		g.TU{Trip: "tf", Vehicle: "9001", Updates: []g.STU{{Seq: 2, Stop: "f2", Time: g.At(14, 45, 0)}}})
	ts, tus, err := live.ParseTripUpdates(raw)
	if err != nil {
		t.Fatal(err)
	}
	src.ApplyTripUpdates(ts, tus, raw)
	b, err := src.Departures(bo+"_2", engine.BoardQuery{N: 10, Window: 3 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, d := range b.StopTimes {
		if d.GTFSTripID == "ta" {
			found = true
			if !d.RealTime || !d.Departure.Equal(g.At(14, 43, 0)) {
				t.Errorf("prediction at the rewritten stop: %+v", d)
			}
		}
	}
	if !found {
		t.Fatal("ta not on the board")
	}
	// Buses: Ferrara's is another source's.
	vts, vs, err := live.ParseVehicles(g.Vehicles(now,
		g.VP{Label: "5581", Trip: "ta", Route: "r1", Lat: 44.495, Lon: 11.345},
		g.VP{Label: "9001", Trip: "tf", Route: "r4", Lat: 44.835, Lon: 11.615}))
	if err != nil {
		t.Fatal(err)
	}
	src.ApplyVehicles(vts, vs)
	all := src.Vehicles(engine.VehicleFilter{})
	if len(all) != 1 || all[0].ID != "5581" {
		t.Fatalf("vehicles %+v, want Bologna's only", all)
	}
	if l := src.Vehicles(engine.VehicleFilter{Line: bo + "_11"}); len(l) != 1 {
		t.Fatalf("line 11 must include its variants: %+v", l)
	}
	// The served feed: Bologna's trips, stops as served.
	out, err := src.CorrectedTripUpdates()
	if err != nil {
		t.Fatal(err)
	}
	var m rt.FeedMessage
	if err := proto.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Entity) != 1 || m.Entity[0].GetTripUpdate().GetTrip().GetTripId() != "ta" ||
		m.Entity[0].GetTripUpdate().StopTimeUpdate[0].GetStopId() != "2" {
		t.Fatalf("corrected feed: %v", &m)
	}
}
