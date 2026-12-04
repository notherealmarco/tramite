package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

// Why a departure time is what it is. The first ones are MOTIS's
// TimestampReason values; ours: INFERRED, no forecast but a known bus should
// run it (see infer); NO_BUS, timetable only and the trip should have left
// its first stop already with no bus on it (see MissingBusQuirk).
const (
	ReasonNoRT       = "NO_RT_DATA"
	ReasonPredicted  = "PREDICTED"
	ReasonPropagated = "PROPAGATED"
	ReasonInferred   = "INFERRED"
	ReasonNoBus      = "NO_BUS"
)

var ErrNotFound = errors.New("not found")

type Place struct {
	StopID string  `json:"stopId"`
	Name   string  `json:"name"`
	Lat    float64 `json:"lat"`
	Lon    float64 `json:"lon"`
}

type VehicleRef struct {
	ID string `json:"id"`
	// Started: the bus has left the first stop of this trip. Absent for an
	// inferred bus (it is still on its previous trip, or parked).
	Started             *bool  `json:"started,omitempty"`
	CurrentStopSequence int32  `json:"currentStopSequence,omitempty"`
	CurrentStatus       string `json:"currentStatus,omitempty"`
	// Where the bus is (live buses only; not on a stop's board, see
	// Departures).
	Lat       float64   `json:"lat,omitempty"`
	Lon       float64   `json:"lon,omitempty"`
	Bearing   float32   `json:"bearing,omitempty"`
	Timestamp time.Time `json:"timestamp,omitzero"`
	// Estimated: lat, lon and bearing are where the bus should be now
	// (position_estimate); gpsLat, gpsLon are its last fix, taken at
	// timestamp.
	Estimated bool    `json:"estimated,omitempty"`
	GPSLat    float64 `json:"gpsLat,omitempty"`
	GPSLon    float64 `json:"gpsLon,omitempty"`
	// How crowded the bus is now (GTFS-RT OccupancyStatus: EMPTY,
	// MANY_SEATS_AVAILABLE, FEW_SEATS_AVAILABLE, STANDING_ROOM_ONLY,
	// CRUSHED_STANDING_ROOM_ONLY, FULL, NOT_ACCEPTING_PASSENGERS), when the
	// feed reports it. Not given for an inferred bus: it is still on its
	// previous trip.
	OccupancyStatus     string  `json:"occupancyStatus,omitempty"`
	OccupancyPercentage *uint32 `json:"occupancyPercentage,omitempty"`
}

// StopTime is one departure from a stop, named after MOTIS's StopTime. Where
// its trip ends nothing leaves: the row is the trip's arrival there, without
// scheduledDeparture and departure (zero, left out of the JSON).
type StopTime struct {
	Source         string `json:"source"`
	TripID         string `json:"tripId"`
	GTFSTripID     string `json:"gtfsTripId"`
	ServiceDate    string `json:"serviceDate"`
	RouteID        string `json:"routeId"`
	RouteShortName string `json:"routeShortName"`
	RouteColor     string `json:"routeColor,omitempty"`
	RouteTextColor string `json:"routeTextColor,omitempty"`
	// RouteFriendlyName: what passengers call the line, when it isn't
	// routeShortName (a route override).
	RouteFriendlyName string `json:"routeFriendlyName,omitempty"`
	RouteType         int    `json:"routeType"`
	// LineID and DestinationID: the trip's line and where it ends (see
	// Lines).
	LineID        string `json:"lineId,omitempty"`
	DestinationID string `json:"destinationId,omitempty"`
	DirectionID   *int8  `json:"directionId,omitempty"`
	Headsign      string `json:"headsign"`
	// TripShortName is the feed's trip_short_name, as MOTIS names it: the
	// train number for trains, often an internal code for buses.
	TripShortName      string    `json:"tripShortName,omitempty"`
	StopID             string    `json:"stopId"`
	StopSequence       int32     `json:"stopSequence"`
	ScheduledArrival   time.Time `json:"scheduledArrival"`
	Arrival            time.Time `json:"arrival"`
	ScheduledDeparture time.Time `json:"scheduledDeparture,omitzero"`
	Departure          time.Time `json:"departure,omitzero"`
	// RealTime and DepartureTimestampReason are about the row's time (At):
	// the arrival where the trip ends.
	RealTime                 bool        `json:"realTime"`
	DepartureTimestampReason string      `json:"departureTimestampReason"`
	Cancelled                bool        `json:"cancelled,omitempty"`
	TripFrom                 Place       `json:"tripFrom"`
	TripTo                   Place       `json:"tripTo"`
	Vehicle                  *VehicleRef `json:"vehicle,omitempty"`
	// To: the trip's arrival at the stop a board was asked for with
	// BoardQuery.To; absent otherwise.
	To *ToArrival `json:"to,omitempty"`
}

// ToArrival is a trip's arrival at a later stop (BoardQuery.To), by the same
// rules as any row's time; realTime and the reason are the row's own.
type ToArrival struct {
	Arrival          time.Time `json:"arrival"`
	ScheduledArrival time.Time `json:"scheduledArrival"`
}

// At is when the trip is at the stop: its departure, or its arrival where it
// ends.
func (d StopTime) At() time.Time {
	if d.Departure.IsZero() {
		return d.Arrival
	}
	return d.Departure
}

type Board struct {
	Stop      Place      `json:"stop"`
	StopTimes []StopTime `json:"stopTimes"`
}

const lookback = 90 * time.Minute // late buses still to come

// Prefix of this source's ids in the API: its Transitous feed id when
// configured (ids then match Transitous), else its own id.
func (s *Source) Prefix() string {
	if s.Cfg.TransitousFeedID != "" {
		return s.Cfg.TransitousFeedID
	}
	return s.Cfg.ID
}

// localID strips the prefix from a stop or route id ("it-Lazio-Rome_71527").
func (s *Source) localID(id string) string { return strings.TrimPrefix(id, s.Prefix()+"_") }

// Owns tells whether an API id (stop, route or trip) belongs to this source.
func (s *Source) Owns(id string) bool {
	p := s.Prefix() + "_"
	if strings.HasPrefix(id, p) {
		return true
	}
	// Trip ids: <date>_<HH:MM>_<prefix>_<trip>.
	if date, rest, ok := strings.Cut(id, "_"); ok && len(date) == 8 {
		if _, rest, ok := strings.Cut(rest, "_"); ok {
			return strings.HasPrefix(rest, p)
		}
	}
	return false
}

// resolveTripID reads an API trip id: <date>_<HH:MM>_<prefix>_<trip>
// (Transitous form), or a plain GTFS trip id (run around now).
func (s *Source) resolveTripID(id string, now time.Time) (TripDay, bool) {
	f := s.st.feed
	if date, rest, ok := strings.Cut(id, "_"); ok && len(date) == 8 {
		if _, rest, ok := strings.Cut(rest, "_"); ok {
			if raw, ok := strings.CutPrefix(rest, s.Prefix()+"_"); ok {
				if t, ok := f.TripIdx[raw]; ok && f.Trips[t].First >= 0 {
					if d, err := strconv.Atoi(date); err == nil {
						return TripDay{t, d}, true
					}
				}
			}
		}
	}
	t, ok := f.TripIdx[strings.TrimPrefix(id, s.Prefix()+"_")]
	if !ok || f.Trips[t].First < 0 {
		return TripDay{}, false
	}
	return TripDay{t, s.guessDate(t, now)}, true
}

// resolveRun finds the trip a Transitous trip id (<date>_<HH:MM>_...) stands
// for when its GTFS id is unknown here: running that day, first departure
// in that minute, calling at stop, of line when given.
func (s *Source) resolveRun(id string, stop int32, line string) (TripDay, bool) {
	f := s.st.feed
	date, rest, ok := strings.Cut(id, "_")
	hhmm, _, ok2 := strings.Cut(rest, "_")
	d, err := strconv.Atoi(date)
	h, m, ok3 := strings.Cut(hhmm, ":")
	hi, err1 := strconv.Atoi(h)
	mi, err2 := strconv.Atoi(m)
	if !ok || !ok2 || !ok3 || len(date) != 8 || err != nil || err1 != nil || err2 != nil {
		return TripDay{}, false
	}
	start := int32(hi*60 + mi)
	number := s.lineNumber(line) // the stop sets the place: the number is enough
	var found []int32
	for _, i := range f.ByStop[stop] {
		t := f.StopTimes[i].Trip
		tr := &f.Trips[t]
		if f.StartDep(t)/60 != start || !f.Active(tr.Service, d) {
			continue
		}
		if line != "" && !strings.EqualFold(f.Routes[tr.Route].Line(), number) {
			continue
		}
		if !slices.Contains(found, t) {
			found = append(found, t)
		}
	}
	if len(found) == 1 || (len(found) > 1 && line != "") {
		return TripDay{found[0], d}, true
	}
	return TripDay{}, false
}

func (s *Source) place(stop int32) Place {
	st := &s.st.feed.Stops[stop]
	return Place{StopID: s.Prefix() + "_" + st.ID, Name: st.Name, Lat: st.Lat, Lon: st.Lon}
}

// tripID in Transitous (MOTIS) form: <service date>_<HH:MM start>_<prefix>_<trip id>.
func (s *Source) tripID(td TripDay) string {
	f := s.st.feed
	dep := f.StartDep(td.Trip)
	return fmt.Sprintf("%08d_%02d:%02d_%s_%s", td.Date, dep/3600, dep%3600/60, s.Prefix(), f.Trips[td.Trip].ID)
}

// MaxWindow is the furthest a board looks past its start: the longest
// window, and how far PerLine looks for more rows.
const MaxWindow = 24 * time.Hour

// ErrBadParam: a board was asked for something it can't be (the API answers
// 400).
var ErrBadParam = errors.New("bad parameter")

// BoardQuery is what a stop's board is asked for. Zero optional fields
// leave the board as it is without them.
type BoardQuery struct {
	N      int           // at most this many rows; 0: all
	Window time.Duration // rows at the stop before From + Window
	// From: where the board starts (zero: now). Rows at the stop before it
	// are left out; Window and PerLine count from it. Every other rule
	// (gone, cancelled, lookback, inference, NO_BUS) still goes by now.
	From time.Time
	// PerLine: after the window, each line gets more rows, up to MaxWindow
	// from From, until it has PerLine. A line is its routeShortName with To,
	// else routeShortName and headsign. Only rows that can be taken count,
	// and only they are added: not cancelled, not an arrival only. None are
	// made up: fewer when the timetable has fewer.
	PerLine int
	// Lines: only rows of these lines (routeShortName, case ignored).
	Lines []string
	// To: an API stop id. Only trips that call there after this stop (the
	// first visit after it), let passengers off there and are not cancelled
	// or skipping it there; each row then has To.
	To string
}

// Departures from a stop within the window, soonest first, at most n; with
// them the arrivals of the trips that end there (see StopTime). Window,
// lookback and order go by the time at the stop (At). Rows carry no bus
// position (vehicle keeps id, started, current stop and occupancy):
// positions are in trips and vehicles, and a board then changes only when a
// time does or a bus passes a stop.
func (s *Source) Departures(stopID string, q BoardQuery) (*Board, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.st.feed
	if f == nil {
		return nil, fmt.Errorf("%s: timetable not loaded yet", s.Cfg.ID)
	}
	stop, ok := f.StopIdx[s.localID(stopID)]
	if !ok {
		return nil, ErrNotFound
	}
	to := int32(-1)
	if q.To != "" {
		b, ok := f.StopIdx[s.localID(q.To)]
		if !ok || !s.Owns(q.To) {
			return nil, fmt.Errorf("%w: to: unknown stop %s", ErrBadParam, q.To)
		}
		to = b
	}
	now := s.Now()
	from := q.From
	if from.IsZero() {
		from = now
	}
	if from.After(now.Add(MaxWindow)) {
		return nil, fmt.Errorf("%w: from must be at most %s from now", ErrBadParam, MaxWindow)
	}
	end := from.Add(q.Window) // the window
	reach := end              // how far rows are looked for
	if q.PerLine > 0 && from.Add(MaxWindow).After(reach) {
		reach = from.Add(MaxWindow)
	}
	lines := map[string]bool{}
	for _, l := range q.Lines {
		lines[strings.ToLower(l)] = true
	}

	// Trips at the stop, by the timetable, from the lookback to reach.
	type cand struct {
		td    TripDay
		st    gtfs.StopTime
		b     int32     // To's stop time (index in f.StopTimes), -1 without To
		sched time.Time // by the timetable, at the stop
		line  string    // what PerLine counts by
	}
	var cands []cand
	late := s.Cfg.Quirks.LateBuses
	back := lookback
	if late.Enabled && late.Lookback.Duration > back {
		back = late.Lookback.Duration // further back, trips with live data only
	}
	vehTrip, tus := s.vehTripAt(now), s.tusAt(now)
	idx := f.ByStop[stop]
	for date := f.DateOf(now.Add(-back), -1); date <= f.DateOf(reach, 0); date = nextDate(date) {
		ds := f.ServiceDayStart(date)
		secs := func(t time.Time) int32 { return int32(t.Sub(ds) / time.Second) }
		lo, first, hi := secs(now.Add(-lookback)), secs(now.Add(-back)), secs(reach)
		i := sort.Search(len(idx), func(i int) bool { return f.At(f.StopTimes[idx[i]]) >= first })
		for ; i < len(idx) && f.At(f.StopTimes[idx[i]]) <= hi; i++ {
			st := f.StopTimes[idx[i]]
			tr := &f.Trips[st.Trip]
			td := TripDay{st.Trip, date}
			if f.At(st) < lo && vehTrip[td] == nil && tus[td] == nil {
				continue
			}
			if !f.Active(tr.Service, date) || !served(f, st) {
				continue
			}
			line := f.Routes[tr.Route].Line()
			if len(lines) > 0 && !lines[strings.ToLower(line)] {
				continue
			}
			b := int32(-1)
			if to >= 0 {
				if b = f.NextVisit(idx[i], to); b < 0 || f.StopTimes[b].Drop == 1 {
					continue
				}
			} else {
				line += "\x00" + tr.Headsign
			}
			cands = append(cands, cand{td, st, b, s.sched(date, f.At(st)), line})
		}
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].sched.Before(cands[b].sched) })

	// take is a trip's row, if the board lists it.
	take := func(c cand) (StopTime, bool) {
		d, ok := s.row(c.td, c.st, now, false)
		// A listed row is still to come, so not before now (a bus waiting
		// at its first stop may have a forecast a little in the past).
		if !ok || (d.At().Before(from) && now.Before(from)) {
			return d, false
		}
		if c.b >= 0 {
			bd, _ := s.row(c.td, f.StopTimes[c.b], now, false)
			if bd.Cancelled {
				return d, false
			}
			// Inferred: the delay at this stop carries on, as in a trip
			// (the stop further on may be past inference's max_wait).
			if d.DepartureTimestampReason == ReasonInferred && bd.DepartureTimestampReason == ReasonNoRT {
				bd.Arrival = bd.ScheduledArrival.Add(d.Departure.Sub(d.ScheduledDeparture))
			}
			d.To = &ToArrival{Arrival: bd.Arrival, ScheduledArrival: bd.ScheduledArrival}
		}
		return d, true
	}
	counts := func(d StopTime) bool { return !d.Cancelled && !d.Departure.IsZero() }
	type extra struct {
		d    StopTime
		line string
	}
	out := []StopTime{}
	have := map[string]int{} // rows per line in the window
	var more []extra         // rows past the window, for PerLine
	var later []cand
	for _, c := range cands {
		if c.sched.After(end) {
			later = append(later, c)
			continue
		}
		d, ok := take(c)
		switch {
		case !ok:
		case d.At().Before(end):
			out = append(out, d)
			if counts(d) {
				have[c.line]++
			}
		case q.PerLine > 0 && counts(d) && d.At().Before(reach): // late past the window
			more = append(more, extra{d, c.line})
		}
	}
	if q.PerLine > 0 {
		// Past the window, only rows that count.
		found := maps.Clone(have)
		for _, e := range more {
			found[e.line]++
		}
		for _, c := range later {
			if found[c.line] >= q.PerLine {
				continue
			}
			if d, ok := take(c); ok && counts(d) && d.At().Before(reach) {
				more = append(more, extra{d, c.line})
				found[c.line]++
			}
		}
		sort.SliceStable(more, func(a, b int) bool { return more[a].d.At().Before(more[b].d.At()) })
		for _, e := range more {
			if have[e.line] < q.PerLine {
				out = append(out, e.d)
				have[e.line]++
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].At().Before(out[b].At()) })
	if q.N > 0 && len(out) > q.N {
		out = out[:q.N]
	}
	return &Board{Stop: s.place(stop), StopTimes: out}, nil
}

// nextDate is the day after date (yyyymmdd).
func nextDate(date int) int {
	t := time.Date(date/10000, time.Month(date%10000/100), date%100+1, 12, 0, 0, 0, time.UTC)
	return t.Year()*10000 + int(t.Month())*100 + t.Day()
}

// served: passengers can get on there, or off where the trip ends (nobody
// gets on there, whatever the feed's pickup_type says).
func served(f *gtfs.Feed, st gtfs.StopTime) bool {
	if f.IsLast(st) {
		return st.Drop != 1
	}
	return st.Pickup != 1
}

// row is a trip's stop time at one stop with everything known about it, and
// whether a board should list it (not cancelled long ago, bus not past it,
// not gone). Where the trip ends the row is its arrival: no departure
// fields, and the arrival is the time those rules go by. pos: with the bus's
// position (not on boards).
func (s *Source) row(td TripDay, st gtfs.StopTime, now time.Time, pos bool) (StopTime, bool) {
	f := s.st.feed
	tr := &f.Trips[td.Trip]
	route := &f.Routes[tr.Route]
	end := f.IsLast(st)
	sched := s.sched(td.Date, f.At(st)) // by the timetable, at the stop
	schedArr := s.sched(td.Date, st.Arr)
	d := StopTime{
		Source: s.Cfg.ID, TripID: s.tripID(td), GTFSTripID: tr.ID, ServiceDate: fmt.Sprintf("%08d", td.Date),
		RouteID: s.Prefix() + "_" + route.ID, RouteShortName: route.Line(), RouteColor: route.Color, RouteTextColor: route.TextColor,
		RouteFriendlyName: route.FriendlyName,
		RouteType:         route.Type, Headsign: tr.Headsign, TripShortName: tr.ShortName, StopSequence: st.Seq, StopID: s.place(st.Stop).StopID,
		ScheduledArrival: schedArr.UTC(), Arrival: schedArr.UTC(), DepartureTimestampReason: ReasonNoRT,
		TripFrom: s.place(f.StopTimes[tr.First].Stop), TripTo: s.place(f.LastStop(td.Trip).Stop),
	}
	if !end {
		d.ScheduledDeparture, d.Departure = sched.UTC(), sched.UTC()
	}
	d.LineID, d.DestinationID = s.tripLine(td.Trip)
	if tr.Direction >= 0 {
		dir := tr.Direction
		d.DirectionID = &dir
	}
	visible := true
	first := f.StopTimes[tr.First].Seq == st.Seq
	v := s.vehTripAt(now)[td]
	if v != nil {
		seq, _, status := s.currentStop(td, v, now)
		started := seq == 0 || seq > f.StopTimes[tr.First].Seq
		d.Vehicle = &VehicleRef{ID: v.Key, Started: &started, CurrentStopSequence: seq, CurrentStatus: status,
			OccupancyStatus: v.Occupancy, OccupancyPercentage: v.OccupancyPercentage}
		if pos && v.HasPos {
			d.Vehicle.Lat, d.Vehicle.Lon, d.Vehicle.Bearing = v.Lat, v.Lon, v.Bearing
			d.Vehicle.Timestamp = v.Timestamp.UTC()
			if lat, lon, brg, ok := s.estimate(v.Key, v, now); ok {
				d.Vehicle.GPSLat, d.Vehicle.GPSLon = v.Lat, v.Lon
				d.Vehicle.Lat, d.Vehicle.Lon, d.Vehicle.Bearing, d.Vehicle.Estimated = lat, lon, brg, true
			}
		}
		if seq > st.Seq {
			visible = false // already past this stop
		}
	}
	waiting := v != nil && !*d.Vehicle.Started && first

	at := sched // the time at the stop, from the best source below
	if tu := s.tusAt(now)[td]; tu != nil {
		if tu.Trip.Canceled {
			d.Cancelled = true
			return d, visible && sched.After(now.Add(-time.Minute))
		}
		t, reason, passed, skipped := s.realtimeAt(td, tu, st, sched)
		if passed && !waiting {
			visible = false
		}
		if skipped {
			d.Cancelled = true
		}
		if reason != "" {
			at, d.RealTime, d.DepartureTimestampReason = t, true, reason
		}
	}
	if !d.RealTime {
		in, inferred := s.inferredAt(now)[td]
		if inferred {
			t := sched.Add(in.Delay)
			if t.Sub(now) <= s.Cfg.Quirks.Inference.MaxWait.Duration {
				at, d.DepartureTimestampReason = t, ReasonInferred
				d.Vehicle = &VehicleRef{ID: in.Vehicle}
			}
		} else if v == nil && s.missingBus(td, now) {
			d.DepartureTimestampReason = ReasonNoBus
		}
	}
	// The arrival moves with the departure (same delay); where the trip
	// ends, it is the time at the stop.
	d.Arrival = schedArr.Add(at.Sub(sched)).UTC()
	if !end {
		d.Departure = at.UTC()
	}
	// Gone, unless its bus is still waiting at the first stop (the operator
	// keeps its forecast at "now" until it leaves).
	if at.Before(now.Add(-30*time.Second)) && !waiting {
		visible = false
	}
	return d, visible
}

// missingBus: trip td should have left its first stop more than
// MissingBus.After ago, both feeds are fresh, and neither has it (the
// caller has checked there is no bus on it and no inferred one).
func (s *Source) missingBus(td TripDay, now time.Time) bool {
	q := s.Cfg.Quirks.MissingBus
	if !q.Enabled || !s.vehiclesFresh(now) || !s.tusFresh(now) || s.st.tus[td] != nil {
		return false
	}
	f := s.st.feed
	start := s.sched(td.Date, f.StopTimes[f.Trips[td.Trip].First].Dep)
	return now.Sub(start) > q.After.Duration
}

// TripAt is one trip's row at one stop, whether or not a board would list
// it (bus already past, departure gone): for following a ride. At the stop
// where the trip ends the row is its arrival, as on a board.
//
// A trip id from another version of the timetable (Transitous may lag a
// daily-regenerated feed, whose trip ids change) is matched by run: the
// trip that runs that day, leaves its first stop in that minute (both in
// the id) and calls at this stop; [line] ("<prefix>_<number>") settles it
// when two lines' runs would match, and an ambiguous match without it is
// not found.
func (s *Source) TripAt(stopID, tripID, line string) (*Board, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.st.feed
	if f == nil {
		return nil, fmt.Errorf("%s: timetable not loaded yet", s.Cfg.ID)
	}
	stop, ok := f.StopIdx[s.localID(stopID)]
	if !ok {
		return nil, ErrNotFound
	}
	now := s.Now()
	td, ok := s.resolveTripID(tripID, now)
	if !ok {
		td, ok = s.resolveRun(tripID, stop, line)
	}
	if !ok {
		return nil, ErrNotFound
	}
	out := []StopTime{}
	for _, st := range f.TripStops(td.Trip) {
		if st.Stop == stop {
			d, _ := s.row(td, st, now, true)
			out = append(out, d)
			break
		}
	}
	return &Board{Stop: s.place(stop), StopTimes: out}, nil
}

// realtimeAt: the trip update's time at this stop. A prediction for the stop
// itself, else (also when the feed says "no data" for it) the delay of the
// last prediction before it carried forward.
// passed: the trip has predictions only for later stops (gone by).
func (s *Source) realtimeAt(td TripDay, tu *live.TripUpdate, st gtfs.StopTime, sched time.Time) (t time.Time, reason string, passed, skipped bool) {
	f := s.st.feed
	stopID := f.Stops[st.Stop].ID
	var prev *live.StopTimeUpdate
	for i := range tu.Updates {
		u := &tu.Updates[i]
		if (u.Seq != 0 && u.Seq == st.Seq) || (u.Seq == 0 && u.StopID == stopID) {
			if u.Skipped {
				return t, "", false, true
			}
			// No data for this stop (Rome: the last stop of nearly every
			// trip, with the timetable time in it): the delay of the stop
			// before carries on, as for a stop the feed leaves out.
			if u.NoData {
				break
			}
			if x := u.Time(); !x.IsZero() {
				return x, ReasonPredicted, false, false
			}
			if u.Delay != nil {
				return sched.Add(time.Duration(*u.Delay) * time.Second), ReasonPredicted, false, false
			}
			break
		}
		if u.Seq != 0 && u.Seq < st.Seq && !u.NoData && !u.Skipped {
			prev = u
		}
	}
	if prev != nil {
		for _, x := range f.TripStops(td.Trip) {
			if x.Seq != prev.Seq {
				continue
			}
			var delay time.Duration
			switch {
			case !prev.Dep.IsZero():
				delay = prev.Dep.Sub(s.sched(td.Date, x.Dep))
			case !prev.Arr.IsZero():
				delay = prev.Arr.Sub(s.sched(td.Date, x.Arr))
			case prev.Delay != nil:
				delay = time.Duration(*prev.Delay) * time.Second
			}
			return sched.Add(delay), ReasonPropagated, false, false
		}
	}
	if len(tu.Updates) > 0 && tu.Updates[0].Seq > st.Seq {
		return t, "", true, false
	}
	if tu.Delay != nil {
		return sched.Add(time.Duration(*tu.Delay) * time.Second), ReasonPropagated, false, false
	}
	return t, "", false, false
}
