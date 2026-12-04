package engine

import (
	"sort"
	"strings"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

// VehicleInfo is a live bus for the map.
type VehicleInfo struct {
	Source         string `json:"source"`
	ID             string `json:"id"`
	RouteID        string `json:"routeId,omitempty"`
	RouteShortName string `json:"routeShortName,omitempty"`
	RouteColor     string `json:"routeColor,omitempty"`
	RouteTextColor string `json:"routeTextColor,omitempty"`
	// RouteFriendlyName: what passengers call the line, when it isn't
	// routeShortName (a route override).
	RouteFriendlyName string `json:"routeFriendlyName,omitempty"`
	// RouteType: GTFS route_type, when the route is known.
	RouteType     *int   `json:"routeType,omitempty"`
	Headsign      string `json:"headsign,omitempty"`
	TripShortName string `json:"tripShortName,omitempty"`
	// LineID: its line (see Lines); DestinationID: where its trip ends
	// (a destination of that line), when the trip is known.
	LineID              string  `json:"lineId,omitempty"`
	DestinationID       string  `json:"destinationId,omitempty"`
	TripID              string  `json:"tripId,omitempty"`
	GTFSTripID          string  `json:"gtfsTripId,omitempty"`
	DirectionID         *int8   `json:"directionId,omitempty"`
	Lat                 float64 `json:"lat"`
	Lon                 float64 `json:"lon"`
	Bearing             float32 `json:"bearing,omitempty"`
	Started             *bool   `json:"started,omitempty"`
	CurrentStopSequence int32   `json:"currentStopSequence,omitempty"`
	CurrentStatus       string  `json:"currentStatus,omitempty"`
	OccupancyStatus     string  `json:"occupancyStatus,omitempty"`
	OccupancyPercentage *uint32 `json:"occupancyPercentage,omitempty"`
	StopID              string  `json:"stopId,omitempty"`
	// As in the feed's trip descriptor: service date (YYYYMMDD) and start
	// time (HH:MM:SS) of the trip being run.
	StartDate string    `json:"startDate,omitempty"`
	StartTime string    `json:"startTime,omitempty"`
	Timestamp time.Time `json:"timestamp"`
	// Estimated: lat, lon and bearing are where the bus should be now
	// (position_estimate); gpsLat, gpsLon are its last GPS fix, taken at
	// timestamp. Absent: lat, lon are the fix.
	Estimated bool    `json:"estimated,omitempty"`
	GPSLat    float64 `json:"gpsLat,omitempty"`
	GPSLon    float64 `json:"gpsLon,omitempty"`
}

// BBox in degrees.
type BBox struct{ MinLat, MinLon, MaxLat, MaxLon float64 }

func (b BBox) Contains(lat, lon float64) bool {
	return lat >= b.MinLat && lat <= b.MaxLat && lon >= b.MinLon && lon <= b.MaxLon
}

// Intersects: the two boxes overlap.
func (b BBox) Intersects(o BBox) bool {
	return b.MinLat <= o.MaxLat && o.MinLat <= b.MaxLat && b.MinLon <= o.MaxLon && o.MinLon <= b.MaxLon
}

// Covers: the area touches the source's stops (their bounding box); false
// before a timetable is loaded.
func (s *Source) Covers(box BBox) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.st.extent != nil && s.st.extent.Intersects(box)
}

// extent is the bounding box of a timetable's stops (nil if none has a
// position).
func extent(stops []gtfs.Stop) *BBox {
	var b *BBox
	for _, st := range stops {
		if st.Lat == 0 && st.Lon == 0 {
			continue
		}
		if b == nil {
			b = &BBox{st.Lat, st.Lon, st.Lat, st.Lon}
			continue
		}
		b.MinLat, b.MaxLat = min(b.MinLat, st.Lat), max(b.MaxLat, st.Lat)
		b.MinLon, b.MaxLon = min(b.MinLon, st.Lon), max(b.MaxLon, st.Lon)
	}
	return b
}

// VehicleFilter selects live buses; empty fields match everything.
type VehicleFilter struct {
	// Line: an API line id (see Lines): "<prefix>_<number>@<route_id>" is
	// that line; "<prefix>_<number>" ("it-Lazio-Rome_85") every GTFS route
	// with that short name.
	Line string
	// Route: one GTFS route exactly, the API route id "<prefix>_<route_id>".
	Route string
	Box   *BBox
}

// Vehicles returns the live buses matching f.
func (s *Source) Vehicles(f VehicleFilter) []VehicleInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []VehicleInfo{}
	now := s.Now()
	number := s.lineNumber(f.Line)
	scoped, li := strings.Contains(f.Line, "@"), int32(-1)
	if scoped {
		li, _ = s.lineOf(f.Line)
	}
	for k, v := range s.vehiclesAt(now) {
		if !v.HasPos {
			continue
		}
		vi := s.vehicleInfo(k, v, now)
		if f.Box != nil && !f.Box.Contains(vi.Lat, vi.Lon) {
			continue
		}
		if (f.Route != "" && vi.RouteID != f.Route) || (f.Line != "" && !strings.EqualFold(vi.RouteShortName, number)) {
			continue
		}
		// A scoped id: that line's buses (none if it names no line now).
		if scoped && (li < 0 || vi.LineID != s.Prefix()+"_"+s.st.lines.lines[li].id) {
			continue
		}
		out = append(out, vi)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

func (vi *VehicleInfo) setRoute(r *gtfs.Route) {
	t := r.Type
	vi.RouteShortName, vi.RouteColor, vi.RouteTextColor, vi.RouteFriendlyName, vi.RouteType = r.Line(), r.Color, r.TextColor, r.FriendlyName, &t
}

func (s *Source) vehicleInfo(key string, v *live.Vehicle, now time.Time) VehicleInfo {
	vi := VehicleInfo{Source: s.Cfg.ID, ID: key, Lat: v.Lat, Lon: v.Lon, Bearing: v.Bearing,
		CurrentStopSequence: v.Seq, CurrentStatus: v.Status, StopID: v.StopID, Timestamp: v.Timestamp.UTC(),
		OccupancyStatus: v.Occupancy, OccupancyPercentage: v.OccupancyPercentage,
		RouteID: v.Trip.RouteID, GTFSTripID: v.Trip.TripID, StartDate: v.Trip.StartDate, StartTime: v.Trip.StartTime}
	if lat, lon, brg, ok := s.estimate(key, v, now); ok {
		vi.GPSLat, vi.GPSLon = vi.Lat, vi.Lon
		vi.Lat, vi.Lon, vi.Bearing, vi.Estimated = lat, lon, brg, true
	}
	f := s.st.feed
	if f == nil {
		return vi
	}
	if td, ok := s.vehOfAt(now)[key]; ok {
		tr := &f.Trips[td.Trip]
		r := &f.Routes[tr.Route]
		vi.RouteID = r.ID
		vi.setRoute(r)
		vi.Headsign, vi.TripShortName, vi.TripID, vi.GTFSTripID = tr.Headsign, tr.ShortName, s.tripID(td), tr.ID
		vi.LineID, vi.DestinationID = s.tripLine(td.Trip)
		if tr.Direction >= 0 {
			d := tr.Direction
			vi.DirectionID = &d
		}
		seq, stopID, status := s.currentStop(td, v, now)
		vi.CurrentStopSequence, vi.StopID, vi.CurrentStatus = seq, stopID, status
		started := seq == 0 || seq > f.StopTimes[tr.First].Seq
		vi.Started = &started
	} else if ri, ok := f.RouteIdx[v.Trip.RouteID]; ok {
		r := &f.Routes[ri]
		vi.setRoute(r)
		vi.LineID = s.routeLineID(ri)
	}
	if vi.StopID != "" {
		vi.StopID = s.Prefix() + "_" + vi.StopID
	}
	if vi.RouteID != "" {
		vi.RouteID = s.Prefix() + "_" + vi.RouteID
	}
	if vi.TripID == "" && vi.GTFSTripID != "" {
		vi.TripID = s.Prefix() + "_" + vi.GTFSTripID
	}
	return vi
}

// Status of the source's feeds, for /v1/sources.
type Status struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	TransitousFeed string `json:"transitousFeedId,omitempty"`
	// IDPrefix starts every stop, route and trip id of this source (after
	// the date and time in trip ids): how clients tell what it covers.
	IDPrefix      string    `json:"idPrefix"`
	StaticVersion string    `json:"staticVersion,omitempty"`
	Trips         int       `json:"trips"`
	Vehicles      int       `json:"vehicles"`
	VehiclesAt    time.Time `json:"vehiclesAt,omitzero"`
	TripUpdates   int       `json:"tripUpdates"`
	TripUpdatesAt time.Time `json:"tripUpdatesAt,omitzero"`
	// Stale: the feed's last version is older than max_age; its data is ignored.
	VehiclesStale    bool `json:"vehiclesStale"`
	TripUpdatesStale bool `json:"tripUpdatesStale"`
	Ghosts           int  `json:"ghosts"`
	Inferred         int  `json:"inferred"`
	// Routes: the configured overrides of names and colors, for clients to
	// apply to these lines from other backends. routeId is prefixed.
	Routes []config.RouteOverride `json:"routes,omitempty"`
	// BBox: the area of the source's stops as [minLat, minLon, maxLat,
	// maxLon], for clients to ask only the sources covering a place.
	// Absent before a timetable is loaded.
	BBox []float64 `json:"bbox,omitempty"`
}

func (s *Source) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Status{ID: s.Cfg.ID, Name: s.Cfg.Name, TransitousFeed: s.Cfg.TransitousFeedID, IDPrefix: s.Prefix(),
		Vehicles: len(s.st.vehicles), VehiclesAt: s.st.vehTS.UTC(), TripUpdates: len(s.st.tus),
		TripUpdatesAt: s.st.tuTS.UTC(), Ghosts: len(s.st.ghosts), Inferred: len(s.inferredAt(s.Now()))}
	now := s.Now()
	st.VehiclesStale = s.st.vehicles != nil && !s.vehiclesFresh(now)
	st.TripUpdatesStale = s.st.tus != nil && !s.tusFresh(now)
	if f := s.st.feed; f != nil {
		st.StaticVersion, st.Trips = f.Version, len(f.Trips)
	}
	if b := s.st.extent; b != nil {
		st.BBox = []float64{b.MinLat, b.MinLon, b.MaxLat, b.MaxLon}
	}
	for _, o := range s.Cfg.Routes {
		if o.Route != "" {
			o.Route = s.Prefix() + "_" + o.Route
		}
		st.Routes = append(st.Routes, o)
	}
	return st
}
