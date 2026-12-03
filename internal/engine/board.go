package engine

import (
	"errors"
	"fmt"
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
	// Where the bus is (live buses only).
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
	DirectionID       *int8  `json:"directionId,omitempty"`
	Headsign          string `json:"headsign"`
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
	number := strings.TrimPrefix(line, s.Prefix()+"_")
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

// Departures from a stop within window, soonest first, at most n; with them
// the arrivals of the trips that end there (see StopTime). Window, lookback
// and order go by the time at the stop (At).
func (s *Source) Departures(stopID string, n int, window time.Duration) (*Board, error) {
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
	out := []StopTime{}
	late := s.Cfg.Quirks.LateBuses
	vehTrip, tus := s.vehTripAt(now), s.tusAt(now)
	for _, off := range []int{-1, 0} {
		date := f.DateOf(now, off)
		ds := f.ServiceDayStart(date)
		lo := int32(now.Add(-lookback).Sub(ds) / time.Second)
		hi := int32(now.Add(window).Sub(ds) / time.Second)
		// From further back (late_buses), only trips with live data.
		from := lo
		if late.Enabled && late.Lookback.Duration > lookback {
			from = int32(now.Add(-late.Lookback.Duration).Sub(ds) / time.Second)
		}
		idx := f.ByStop[stop]
		i := sort.Search(len(idx), func(i int) bool { return f.At(f.StopTimes[idx[i]]) >= from })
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
			if d, ok := s.departure(td, st, now, window); ok {
				out = append(out, d)
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].At().Before(out[b].At()) })
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return &Board{Stop: s.place(stop), StopTimes: out}, nil
}

// served: passengers can get on there, or off where the trip ends (nobody
// gets on there, whatever the feed's pickup_type says).
func served(f *gtfs.Feed, st gtfs.StopTime) bool {
	if f.IsLast(st) {
		return st.Drop != 1
	}
	return st.Pickup != 1
}

func (s *Source) departure(td TripDay, st gtfs.StopTime, now time.Time, window time.Duration) (StopTime, bool) {
	d, visible := s.row(td, st, now)
	return d, visible && d.At().Before(now.Add(window))
}

// row is a trip's stop time at one stop with everything known about it, and
// whether a board should list it (not cancelled long ago, bus not past it,
// not gone). Where the trip ends the row is its arrival: no departure
// fields, and the arrival is the time those rules go by.
func (s *Source) row(td TripDay, st gtfs.StopTime, now time.Time) (StopTime, bool) {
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
		if v.HasPos {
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
			d, _ := s.row(td, st, now)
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
