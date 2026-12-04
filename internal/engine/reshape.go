package engine

import (
	rt "github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"

	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

// Reshaping (config agency, stop_ids, line_variants) serves part of a feed,
// under the ids Transitous uses: BusOne's TPER bundles Bologna and Ferrara
// with prefixed stop ids ("b6059") and variants as lines ("11A").

// LoadOptions: how this source's timetable is reshaped while it loads.
func (s *Source) LoadOptions() gtfs.Options {
	o := gtfs.Options{Agency: s.Cfg.Agency}
	if rw := s.Cfg.StopIDs; rw != nil {
		o.StopID = rw.Apply
	}
	if rw := s.Cfg.LineVariants; rw != nil {
		o.LineVariant = rw.Apply
	}
	o.Shapes = s.Cfg.PositionEstimate.Enabled
	o.Paths = true // trips and lines are drawn with them (/v1/shapes)
	return o
}

// stopID: a realtime stop id as the timetable has it.
func (s *Source) stopID(id string) string {
	if rw := s.Cfg.StopIDs; rw != nil && id != "" {
		id, _ = rw.Apply(id)
	}
	return id
}

// localizeVehicles rewrites the vehicles' stop ids (once, as they arrive).
func (s *Source) localizeVehicles(vs []live.Vehicle) {
	if s.Cfg.StopIDs == nil {
		return
	}
	for i := range vs {
		vs[i].StopID = s.stopID(vs[i].StopID)
	}
}

// localizeTripUpdates rewrites the trip updates' stop ids.
func (s *Source) localizeTripUpdates(tus []live.TripUpdate) {
	if s.Cfg.StopIDs == nil {
		return
	}
	for i := range tus {
		for j := range tus[i].Updates {
			tus[i].Updates[j].StopID = s.stopID(tus[i].Updates[j].StopID)
		}
	}
}

// foreign: with an agency filter, a realtime trip whose trip and route the
// timetable doesn't have belongs to another agency (another source).
// Caller holds mu, with a timetable loaded.
func (s *Source) foreign(r live.TripRef) bool {
	if s.Cfg.Agency == "" {
		return false
	}
	f := s.st.feed
	if _, ok := f.TripIdx[r.TripID]; ok {
		return false
	}
	_, ok := f.RouteIdx[r.RouteID]
	return !ok
}

// localizeFeed: the upstream trip updates as this source serves them:
// other agencies' trips left out, stop ids rewritten. Caller holds mu.
func (s *Source) localizeFeed(m *rt.FeedMessage) {
	if s.Cfg.Agency == "" && s.Cfg.StopIDs == nil {
		return
	}
	kept := m.Entity[:0]
	for _, e := range m.Entity {
		tu := e.GetTripUpdate()
		if tu == nil {
			kept = append(kept, e)
			continue
		}
		if s.st.feed != nil && s.foreign(live.TripRef{TripID: tu.GetTrip().GetTripId(), RouteID: tu.GetTrip().GetRouteId()}) {
			continue
		}
		for _, u := range tu.StopTimeUpdate {
			if u.StopId != nil {
				id := s.stopID(u.GetStopId())
				u.StopId = &id
			}
		}
		kept = append(kept, e)
	}
	m.Entity = kept
}
