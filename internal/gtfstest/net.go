package gtfstest

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Net is a made-up network for tests of lines: stops placed in metres from
// an origin, routes of several agencies, and trips as lists of stops.
type Net struct {
	Lat, Lon float64 // the origin
	Stops    []NetStop
	Routes   []NetRoute
	// Shapes by id: points in metres (east, north) from the origin.
	Shapes map[string][][2]float64
}

type NetStop struct {
	ID          string
	East, North float64 // metres from the origin
}

type NetRoute struct {
	ID, Agency, Name string
	Type             int // route_type (0: bus, 3)
	Trips            []NetTrip
}

type NetTrip struct {
	ID    string
	Stops []string
	Start string // HH:MM:SS at the first stop; 2 minutes to each next one
	Dir   int    // direction_id, -1 for none
	Shape string
}

// Point is the position e metres east and n metres north of the origin.
func (n Net) Point(e, north float64) (lat, lon float64) {
	lat = n.Lat + north/110540
	lon = n.Lon + e/(111320*math.Cos(n.Lat*math.Pi/180))
	return lat, lon
}

// Zip is the network as a GTFS zip (timezone Europe/Rome, every day of
// 2026-2027).
func (n Net) Zip() []byte {
	agencies := map[string]bool{}
	for _, r := range n.Routes {
		agencies[r.Agency] = true
	}
	var ag []string
	for a := range agencies {
		ag = append(ag, a)
	}
	sort.Strings(ag)
	var b strings.Builder
	b.WriteString("agency_id,agency_name,agency_url,agency_timezone\n")
	for _, a := range ag {
		fmt.Fprintf(&b, "%s,%s,https://x.example,Europe/Rome\n", a, a)
	}
	files := map[string]string{"agency.txt": b.String(),
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"ALL,1,1,1,1,1,1,1,20260101,20271231\n"}
	b.Reset()
	b.WriteString("stop_id,stop_name,stop_lat,stop_lon\n")
	for _, s := range n.Stops {
		lat, lon := n.Point(s.East, s.North)
		fmt.Fprintf(&b, "%s,STOP %s,%.7f,%.7f\n", s.ID, s.ID, lat, lon)
	}
	files["stops.txt"] = b.String()
	var routes, trips, times strings.Builder
	routes.WriteString("route_id,agency_id,route_short_name,route_long_name,route_type\n")
	trips.WriteString("route_id,service_id,trip_id,trip_headsign,direction_id,shape_id\n")
	times.WriteString("trip_id,arrival_time,departure_time,stop_id,stop_sequence\n")
	for _, r := range n.Routes {
		fmt.Fprintf(&routes, "%s,%s,%s,,%d\n", r.ID, r.Agency, r.Name, r.Type)
		for _, t := range r.Trips {
			dir := ""
			if t.Dir >= 0 {
				dir = fmt.Sprint(t.Dir)
			}
			fmt.Fprintf(&trips, "%s,ALL,%s,STOP %s,%s,%s\n", r.ID, t.ID, t.Stops[len(t.Stops)-1], dir, t.Shape)
			var h, m, s int
			fmt.Sscanf(t.Start, "%d:%d:%d", &h, &m, &s)
			at := h*3600 + m*60 + s
			for i, st := range t.Stops {
				x := at + 120*i
				hms := fmt.Sprintf("%02d:%02d:%02d", x/3600, x%3600/60, x%60)
				fmt.Fprintf(&times, "%s,%s,%s,%s,%d\n", t.ID, hms, hms, st, i+1)
			}
		}
	}
	files["routes.txt"], files["trips.txt"], files["stop_times.txt"] = routes.String(), trips.String(), times.String()
	if len(n.Shapes) > 0 {
		b.Reset()
		b.WriteString("shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n")
		for id, pts := range n.Shapes {
			for i, p := range pts {
				lat, lon := n.Point(p[0], p[1])
				fmt.Fprintf(&b, "%s,%.7f,%.7f,%d\n", id, lat, lon, i+1)
			}
		}
		files["shapes.txt"] = b.String()
	}
	return Zip(files)
}
