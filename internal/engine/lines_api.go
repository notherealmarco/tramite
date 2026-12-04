package engine

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
)

// LineInfo is a line for clients: GET /v1/lines (with Distance) and
// GET /v1/lines/{line} (with each destination's stops).
type LineInfo struct {
	Source string `json:"source"`
	// LineID: "<prefix>_<number>" or "<prefix>_<number>@<route_id>" (see
	// Lines).
	LineID            string `json:"lineId"`
	RouteShortName    string `json:"routeShortName"`
	RouteFriendlyName string `json:"routeFriendlyName,omitempty"`
	RouteColor        string `json:"routeColor,omitempty"`
	RouteTextColor    string `json:"routeTextColor,omitempty"`
	RouteType         int    `json:"routeType"`
	// Distance: metres from the point asked about to the line's nearest
	// stop (GET /v1/lines only).
	Distance *float64 `json:"distance,omitempty"`
	// Vehicles: its live buses now.
	Vehicles     int               `json:"vehicles"`
	Destinations []DestinationInfo `json:"destinations"`
}

// DestinationInfo is where trips of a line end (see Lines).
type DestinationInfo struct {
	// ID: the API stop id of the stop most of its trips end at.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Share of the line's trips (all days of the timetable) that end here.
	Share float64 `json:"share"`
	// Along: the destinations along this one (a run that ends earlier on
	// the way there, or goes further on).
	Along []string `json:"along,omitempty"`
	// ShapeID: the path of its usual trip (GET /v1/shapes/{shape}), when
	// the feed has one.
	ShapeID string `json:"shapeId,omitempty"`
	// Stops of its usual trip, in order (GET /v1/lines/{line} only).
	Stops []Place `json:"stops,omitempty"`
}

// MaxLinesWithin: the farthest GET /v1/lines looks from its point.
const MaxLinesWithin = 50000.0

// lineOf: the line an API line id names, when it names one line: a scoped
// id ("<prefix>_5@1324"), or a number that is one line. Caller holds mu.
func (s *Source) lineOf(id string) (int32, bool) {
	ix := s.st.lines
	if ix == nil {
		return -1, false
	}
	number, route, scoped := strings.Cut(strings.TrimPrefix(id, s.Prefix()+"_"), "@")
	if scoped {
		if ri, ok := s.st.feed.RouteIdx[route]; ok {
			if li := ix.routeLine[ri]; li >= 0 && strings.EqualFold(ix.lines[li].number, number) {
				return li, true
			}
		}
		return -1, false
	}
	if ls := ix.byNumber[strings.ToLower(number)]; len(ls) == 1 {
		return ls[0], true
	}
	return -1, false
}

// lineNumber: the number part of an API line id ("<prefix>_5@1324" -> "5").
func (s *Source) lineNumber(id string) string {
	number, _, _ := strings.Cut(strings.TrimPrefix(id, s.Prefix()+"_"), "@")
	return number
}

// routeLineID: the API id of route ri's line ("" before lines are known).
// Caller holds mu.
func (s *Source) routeLineID(ri int32) string {
	ix := s.st.lines
	if ix == nil || ri < 0 || int(ri) >= len(ix.routeLine) || ix.routeLine[ri] < 0 {
		return ""
	}
	return s.Prefix() + "_" + ix.lines[ix.routeLine[ri]].id
}

// tripLine: the API ids of trip t's line and destination. Caller holds mu.
func (s *Source) tripLine(t int32) (lineID, destID string) {
	ix, f := s.st.lines, s.st.feed
	if ix == nil {
		return "", ""
	}
	lineID = s.routeLineID(f.Trips[t].Route)
	if pi := ix.tripPattern[t]; pi >= 0 && lineID != "" {
		l := &ix.lines[ix.routeLine[ix.patterns[pi].route]]
		destID = s.Prefix() + "_" + f.Stops[l.dests[ix.patterns[pi].dest].stop].ID
	}
	return lineID, destID
}

// tripShapeID: the API id of trip t's path, when it has one. Caller holds mu.
func (s *Source) tripShapeID(t int32) string {
	f := s.st.feed
	if sh := f.Trips[t].Shape; sh != "" && f.Paths[sh] != nil {
		return s.Prefix() + "_" + sh
	}
	return ""
}

// LinesNear: the lines called number (or whose friendly name it is) with a
// stop within metres of the point, nearest first.
func (s *Source) LinesNear(number string, lat, lon, within float64) []LineInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ix, f := s.st.lines, s.st.feed
	out := []LineInfo{}
	if ix == nil {
		return out
	}
	want := map[int32]bool{}
	for _, li := range ix.byNumber[strings.ToLower(number)] {
		want[li] = true
	}
	for ri := range f.Routes {
		if r := &f.Routes[ri]; r.FriendlyName != "" && strings.EqualFold(r.FriendlyName, number) && ix.routeLine[ri] >= 0 {
			want[ix.routeLine[ri]] = true
		}
	}
	buses := s.busesPerLine()
	for li := range want {
		l := &ix.lines[li]
		d := math.Inf(1)
		for _, st := range l.stops {
			p := &f.Stops[st]
			d = math.Min(d, planeMeters(lat, lon, p.Lat, p.Lon))
		}
		if d > within {
			continue
		}
		info := s.lineInfo(li, false)
		info.Distance = &d
		info.Vehicles = buses[li]
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b LineInfo) int {
		return cmp.Or(cmp.Compare(*a.Distance, *b.Distance), strings.Compare(a.LineID, b.LineID))
	})
	return out
}

// Line: one line with its destinations' stops (ErrNotFound when the id
// names no line, or a number that is several: ask with the scoped id).
func (s *Source) Line(id string) (*LineInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.st.feed == nil {
		return nil, fmt.Errorf("%s: timetable not loaded yet", s.Cfg.ID)
	}
	li, ok := s.lineOf(id)
	if !ok {
		return nil, ErrNotFound
	}
	info := s.lineInfo(li, true)
	info.Vehicles = s.busesPerLine()[li]
	return &info, nil
}

// Path: the encoded polyline (precision 6) of an API shape id.
func (s *Source) Path(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.st.feed
	if f == nil {
		return "", false
	}
	p, ok := f.Paths[strings.TrimPrefix(id, s.Prefix()+"_")]
	if !ok || !strings.HasPrefix(id, s.Prefix()+"_") {
		return "", false
	}
	return p.Encode(), true
}

// lineInfo describes line li; stops: with each destination's stops.
// Caller holds mu.
func (s *Source) lineInfo(li int32, stops bool) LineInfo {
	ix, f := s.st.lines, s.st.feed
	l := &ix.lines[li]
	r := &f.Routes[l.routes[0]]
	info := LineInfo{Source: s.Cfg.ID, LineID: s.Prefix() + "_" + l.id, RouteShortName: l.number,
		RouteFriendlyName: r.FriendlyName, RouteColor: r.Color, RouteTextColor: r.TextColor, RouteType: r.Type,
		Destinations: make([]DestinationInfo, 0, len(l.dests))}
	destID := func(d *dest) string { return s.Prefix() + "_" + f.Stops[d.stop].ID }
	for di := range l.dests {
		d := &l.dests[di]
		p := &ix.patterns[d.pattern]
		out := DestinationInfo{ID: destID(d), Name: f.Stops[d.stop].Name, Share: float64(d.trips) / float64(max(l.trips, 1))}
		for _, a := range d.along {
			out.Along = append(out.Along, destID(&l.dests[a]))
		}
		if p.shape != "" && f.Paths[p.shape] != nil {
			out.ShapeID = s.Prefix() + "_" + p.shape
		}
		if stops {
			for _, st := range p.stops {
				out.Stops = append(out.Stops, s.place(st))
			}
		}
		info.Destinations = append(info.Destinations, out)
	}
	return info
}

// busesPerLine: live buses now, per line. Caller holds mu.
func (s *Source) busesPerLine() map[int32]int {
	ix, f := s.st.lines, s.st.feed
	out := map[int32]int{}
	for _, td := range s.vehOfAt(s.Now()) {
		if li := ix.routeLine[f.Trips[td.Trip].Route]; li >= 0 {
			out[li]++
		}
	}
	return out
}
