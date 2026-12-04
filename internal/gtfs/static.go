// Package gtfs loads a static GTFS zip into compact in-memory structures:
// stop times as one flat array, indexed per stop and per trip.
package gtfs

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Stop struct {
	ID, Code, Name string
	Lat, Lon       float64
	Parent         string
}

type Route struct {
	ID, ShortName, LongName string
	Color, TextColor        string
	// FriendlyName: what passengers call the line when it isn't its short
	// name (set by Tramite's route overrides, not GTFS).
	FriendlyName string
	Type         int
	Agency       string
}

// Line is what people call the route: its short name, else its id.
func (r *Route) Line() string {
	if r.ShortName != "" {
		return r.ShortName
	}
	return r.ID
}

type Trip struct {
	ID        string
	Route     int32
	Service   int32
	Direction int8 // -1 when unknown
	Headsign  string
	// ShortName is trip_short_name: the train number on Trenitalia's boards
	// ("12694"), an internal run code on Rome's buses.
	ShortName string
	Shape     string
	// StopTimes[First : First+Count] are this trip's stops in order.
	First, Count int32
}

// StopTime times are seconds from the start of the service day (may exceed
// 24h for trips after midnight).
type StopTime struct {
	Trip, Stop   int32
	Seq          int32
	Arr, Dep     int32
	Pickup, Drop uint8 // GTFS pickup_type / drop_off_type (0 regular, 1 none)
}

type service struct {
	weekdays   uint8 // bit 0 = Monday
	start, end int   // yyyymmdd, 0 = none
	added      map[int]bool
	removed    map[int]bool
}

// RunKey identifies a run independently of its trip id: line, direction and
// start time. Realtime feeds sometimes use ids of another timetable version.
type RunKey struct {
	Route     int32
	Direction int8
	Start     int32
}

type Feed struct {
	Stops     []Stop
	Routes    []Route
	Trips     []Trip
	StopTimes []StopTime

	StopIdx  map[string]int32
	RouteIdx map[string]int32
	TripIdx  map[string]int32
	// ByStop[stop] lists stop time indices at that stop, by the time a trip
	// is there (see At).
	ByStop [][]int32
	RunIdx map[RunKey]int32
	// Starts lists every trip by its first departure time.
	Starts []int32
	// byShortName: trips by lowercased trip_short_name.
	byShortName map[string][]int32
	// Shapes by shape_id and StopDist (metres along the trip's shape, NaN
	// unknown; parallel to StopTimes): only when loaded with Options.Shapes.
	Shapes   map[string]*Shape
	StopDist []float32
	// Paths by shape_id: shapes simplified for drawing (Options.Paths).
	Paths map[string]Path

	services   []service
	serviceIdx map[string]int32

	Location *time.Location
	// Hash of the zip, to tell versions apart.
	Version string
}

// Options reshape a feed while it loads (all optional).
type Options struct {
	// Agency keeps only that agency's routes and their trips.
	Agency string
	// StopID maps a feed stop id to the id served; false drops the stop
	// (and its stop times).
	StopID func(string) (string, bool)
	// LineVariant maps a route short name to the line name served; when it
	// matches, the old name becomes the trips' trip_short_name (if empty).
	LineVariant func(string) (string, bool)
	// Shapes loads shapes.txt and where each stop time is along its shape
	// (from shape_dist_traveled), for placing buses along their route.
	Shapes bool
	// Paths loads shapes.txt simplified for drawing (Feed.Paths).
	Paths bool
}

// Load parses a GTFS zip. loc overrides the agency timezone when not nil.
func Load(data []byte, loc *time.Location, version string) (*Feed, error) {
	return LoadWith(data, loc, version, Options{})
}

// LoadWith is Load with opts applied.
func LoadWith(data []byte, loc *time.Location, version string, opts Options) (*Feed, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name[strings.LastIndex(f.Name, "/")+1:]] = f
	}
	f := &Feed{
		StopIdx: map[string]int32{}, RouteIdx: map[string]int32{}, TripIdx: map[string]int32{},
		serviceIdx: map[string]int32{}, RunIdx: map[RunKey]int32{}, Version: version,
	}
	for _, name := range []string{"stops.txt", "routes.txt", "trips.txt", "stop_times.txt"} {
		if files[name] == nil {
			return nil, fmt.Errorf("gtfs: %s missing", name)
		}
	}
	if err := eachRow(files["agency.txt"], func(r row) error {
		if loc == nil && r.get("agency_timezone") != "" {
			l, err := time.LoadLocation(r.get("agency_timezone"))
			if err == nil {
				loc = l
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if loc == nil {
		loc = time.UTC
	}
	f.Location = loc

	// rawStop: the feed's stop ids (stop_times use them) when they are
	// rewritten; nil otherwise (StopIdx serves).
	var rawStop map[string]int32
	if opts.StopID != nil {
		rawStop = map[string]int32{}
	}
	if err := eachRow(files["stops.txt"], func(r row) error {
		id, parent := r.get("stop_id"), r.get("parent_station")
		if opts.StopID != nil {
			raw := id
			var ok bool
			if id, ok = opts.StopID(raw); !ok {
				return nil
			}
			rawStop[raw] = int32(len(f.Stops))
			if parent != "" {
				parent, _ = opts.StopID(parent)
			}
		}
		f.StopIdx[id] = int32(len(f.Stops))
		lat, _ := strconv.ParseFloat(r.get("stop_lat"), 64)
		lon, _ := strconv.ParseFloat(r.get("stop_lon"), 64)
		f.Stops = append(f.Stops, Stop{ID: id, Code: r.get("stop_code"), Name: r.get("stop_name"),
			Lat: lat, Lon: lon, Parent: parent})
		return nil
	}); err != nil {
		return nil, err
	}
	// variant: the route's own short name when LineVariant renamed it.
	variant := map[int32]string{}
	if err := eachRow(files["routes.txt"], func(r row) error {
		if opts.Agency != "" && r.get("agency_id") != opts.Agency {
			return nil
		}
		t, _ := strconv.Atoi(r.get("route_type"))
		name := r.get("route_short_name")
		if opts.LineVariant != nil {
			if base, ok := opts.LineVariant(name); ok && base != name {
				variant[int32(len(f.Routes))] = name
				name = base
			}
		}
		f.RouteIdx[r.get("route_id")] = int32(len(f.Routes))
		f.Routes = append(f.Routes, Route{ID: r.get("route_id"), ShortName: name,
			LongName: r.get("route_long_name"), Color: r.get("route_color"), TextColor: r.get("route_text_color"),
			Type: t, Agency: r.get("agency_id")})
		return nil
	}); err != nil {
		return nil, err
	}
	if err := f.loadCalendar(files["calendar.txt"], files["calendar_dates.txt"]); err != nil {
		return nil, err
	}
	if err := eachRow(files["trips.txt"], func(r row) error {
		route, ok := f.RouteIdx[r.get("route_id")]
		if !ok {
			return nil
		}
		dir := int8(-1)
		if d := r.get("direction_id"); d == "0" || d == "1" {
			dir = int8(d[0] - '0')
		}
		short := r.get("trip_short_name")
		if v, ok := variant[route]; ok && short == "" {
			short = v
		}
		f.TripIdx[r.get("trip_id")] = int32(len(f.Trips))
		f.Trips = append(f.Trips, Trip{ID: r.get("trip_id"), Route: route, Service: f.service(r.get("service_id")),
			Direction: dir, Headsign: r.get("trip_headsign"),
			ShortName: short, Shape: r.get("shape_id"), First: -1})
		return nil
	}); err != nil {
		return nil, err
	}
	f.byShortName = map[string][]int32{}
	for i := range f.Trips {
		if n := f.Trips[i].ShortName; n != "" {
			k := strings.ToLower(n)
			f.byShortName[k] = append(f.byShortName[k], int32(i))
		}
	}
	if rawStop == nil {
		rawStop = f.StopIdx
	}
	if opts.Shapes {
		if err := f.loadShapes(files["shapes.txt"]); err != nil {
			return nil, err
		}
	}
	switch {
	case opts.Paths && opts.Shapes:
		f.pathsFromShapes()
	case opts.Paths:
		if err := f.loadPaths(files["shapes.txt"]); err != nil {
			return nil, err
		}
	}
	if err := f.loadStopTimes(files["stop_times.txt"], rawStop, opts.Shapes); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *Feed) service(id string) int32 {
	if i, ok := f.serviceIdx[id]; ok {
		return i
	}
	f.serviceIdx[id] = int32(len(f.services))
	f.services = append(f.services, service{added: map[int]bool{}, removed: map[int]bool{}})
	return int32(len(f.services) - 1)
}

func (f *Feed) loadCalendar(cal, dates *zip.File) error {
	days := []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}
	if err := eachRow(cal, func(r row) error {
		s := &f.services[f.service(r.get("service_id"))]
		for i, d := range days {
			if r.get(d) == "1" {
				s.weekdays |= 1 << i
			}
		}
		s.start, _ = strconv.Atoi(r.get("start_date"))
		s.end, _ = strconv.Atoi(r.get("end_date"))
		return nil
	}); err != nil {
		return err
	}
	return eachRow(dates, func(r row) error {
		s := &f.services[f.service(r.get("service_id"))]
		d, _ := strconv.Atoi(r.get("date"))
		switch r.get("exception_type") {
		case "1":
			s.added[d] = true
		case "2":
			s.removed[d] = true
		}
		return nil
	})
}

// loadStopTimes reads stop_times; stops are looked up by the feed's ids.
// withDist also reads shape_dist_traveled into f.StopDist (in metres).
func (f *Feed) loadStopTimes(file *zip.File, stopIdx map[string]int32, withDist bool) error {
	st := make([]StopTime, 0, 1<<20)
	var dist []float32 // shape_dist_traveled as in the feed, parallel to st
	err := eachRow(file, func(r row) error {
		trip, ok := f.TripIdx[r.get("trip_id")]
		if !ok {
			return nil
		}
		stop, ok := stopIdx[r.get("stop_id")]
		if !ok {
			return nil
		}
		seq, _ := strconv.Atoi(r.get("stop_sequence"))
		arr, okA := parseTime(r.get("arrival_time"))
		dep, okD := parseTime(r.get("departure_time"))
		if !okA && !okD {
			return nil // untimed stop: not supported yet
		}
		if !okA {
			arr = dep
		}
		if !okD {
			dep = arr
		}
		pu, _ := strconv.Atoi(r.get("pickup_type"))
		do, _ := strconv.Atoi(r.get("drop_off_type"))
		st = append(st, StopTime{Trip: trip, Stop: stop, Seq: int32(seq), Arr: arr, Dep: dep, Pickup: uint8(pu), Drop: uint8(do)})
		if withDist {
			d, err := strconv.ParseFloat(r.get("shape_dist_traveled"), 32)
			if err != nil {
				d = math.NaN()
			}
			dist = append(dist, float32(d))
		}
		return nil
	})
	if err != nil {
		return err
	}
	less := func(a, b *StopTime) bool {
		if a.Trip != b.Trip {
			return a.Trip < b.Trip
		}
		return a.Seq < b.Seq
	}
	if withDist {
		// Sort an index so the distances follow their stop times.
		idx := make([]int32, len(st))
		for i := range idx {
			idx[i] = int32(i)
		}
		sort.Slice(idx, func(i, j int) bool { return less(&st[idx[i]], &st[idx[j]]) })
		sorted, sd := make([]StopTime, len(st)), make([]float32, len(st))
		for i, j := range idx {
			sorted[i], sd[i] = st[j], dist[j]
		}
		st, f.StopDist = sorted, sd
	} else {
		sort.Slice(st, func(i, j int) bool { return less(&st[i], &st[j]) })
	}
	// Exact-size copies: the growing slice can be twice as big as needed.
	f.StopTimes = slices.Clone(st)
	st = f.StopTimes
	perStop := make([]int32, len(f.Stops))
	for i := range st {
		perStop[st[i].Stop]++
	}
	flat := make([]int32, len(st))
	f.ByStop = make([][]int32, len(f.Stops))
	off := 0
	for i, n := range perStop {
		f.ByStop[i] = flat[off : off : off+int(n)]
		off += int(n)
	}
	for i := range st {
		t := &f.Trips[st[i].Trip]
		if t.First < 0 {
			t.First = int32(i)
		}
		t.Count++
		f.ByStop[st[i].Stop] = append(f.ByStop[st[i].Stop], int32(i))
	}
	for _, idx := range f.ByStop {
		sort.Slice(idx, func(a, b int) bool { return f.At(st[idx[a]]) < f.At(st[idx[b]]) })
	}
	for i := range f.Trips {
		t := &f.Trips[i]
		if t.First >= 0 {
			f.RunIdx[RunKey{t.Route, t.Direction, st[t.First].Dep}] = int32(i)
			f.Starts = append(f.Starts, int32(i))
		}
	}
	sort.Slice(f.Starts, func(a, b int) bool { return f.StartDep(f.Starts[a]) < f.StartDep(f.Starts[b]) })
	if withDist {
		f.stopDistToMetres()
	}
	return nil
}

// TripsByShortName lists the trips whose trip_short_name is name (case
// ignored), e.g. a train number.
func (f *Feed) TripsByShortName(name string) []int32 {
	return f.byShortName[strings.ToLower(name)]
}

// TripStops returns trip t's stop times in order.
func (f *Feed) TripStops(t int32) []StopTime {
	tr := &f.Trips[t]
	if tr.First < 0 {
		return nil
	}
	return f.StopTimes[tr.First : tr.First+tr.Count]
}

// StartDep is a trip's first departure (seconds from service day start).
func (f *Feed) StartDep(t int32) int32 { return f.StopTimes[f.Trips[t].First].Dep }

// LastStop is a trip's final stop time.
func (f *Feed) LastStop(t int32) StopTime {
	tr := &f.Trips[t]
	return f.StopTimes[tr.First+tr.Count-1]
}

// IsLast tells whether st is its trip's final stop time.
func (f *Feed) IsLast(st StopTime) bool { return f.LastStop(st.Trip).Seq == st.Seq }

// NextVisit is the trip's first call at stop after stop time i (an index in
// StopTimes), as an index in StopTimes; -1 if it doesn't call there again.
func (f *Feed) NextVisit(i int32, stop int32) int32 {
	tr := &f.Trips[f.StopTimes[i].Trip]
	for j := i + 1; j < tr.First+tr.Count; j++ {
		if f.StopTimes[j].Stop == stop {
			return j
		}
	}
	return -1
}

// At is when st's trip is at its stop (seconds from service day start): its
// departure, or its arrival where the trip ends (nothing leaves there).
func (f *Feed) At(st StopTime) int32 {
	if f.IsLast(st) {
		return st.Arr
	}
	return st.Dep
}

// Active tells whether a service runs on date (yyyymmdd).
func (f *Feed) Active(svc int32, date int) bool {
	s := &f.services[svc]
	if s.removed[date] {
		return false
	}
	if s.added[date] {
		return true
	}
	if s.start == 0 || date < s.start || date > s.end {
		return false
	}
	y, m, d := date/10000, date%10000/100, date%100
	wd := (int(time.Date(y, time.Month(m), d, 12, 0, 0, 0, time.UTC).Weekday()) + 6) % 7
	return s.weekdays&(1<<wd) != 0
}

// ServiceDayStart is the GTFS reference time of a service date: noon minus
// 12 hours, local time (right across DST changes).
func (f *Feed) ServiceDayStart(date int) time.Time {
	return time.Date(date/10000, time.Month(date%10000/100), date%100, 12, 0, 0, 0, f.Location).Add(-12 * time.Hour)
}

// DateOf is the yyyymmdd of t in the feed's timezone, shifted by days.
func (f *Feed) DateOf(t time.Time, days int) int {
	l := t.In(f.Location).AddDate(0, 0, days)
	return l.Year()*10000 + int(l.Month())*100 + l.Day()
}

func parseTime(s string) (int32, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	p := strings.Split(s, ":")
	if len(p) != 3 {
		return 0, false
	}
	h, e1 := strconv.Atoi(p[0])
	m, e2 := strconv.Atoi(p[1])
	sec, e3 := strconv.Atoi(p[2])
	if e1 != nil || e2 != nil || e3 != nil {
		return 0, false
	}
	return int32(h*3600 + m*60 + sec), true
}

type row struct {
	rec []string
	col map[string]int
}

func (r row) get(name string) string {
	if i, ok := r.col[name]; ok && i < len(r.rec) {
		return strings.TrimSpace(r.rec[i])
	}
	return ""
}

// eachRow calls fn for every record of an optional CSV file.
func eachRow(file *zip.File, fn func(row) error) error {
	if file == nil {
		return nil
	}
	rc, err := file.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	cr := csv.NewReader(rc)
	cr.ReuseRecord = true
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	head, err := cr.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	col := map[string]int{}
	for i, h := range head {
		col[strings.TrimPrefix(strings.TrimSpace(h), "\ufeff")] = i
	}
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", file.Name, err)
		}
		if err := fn(row{rec, col}); err != nil {
			return err
		}
	}
}
