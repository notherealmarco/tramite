package api

import (
	"cmp"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
)

const defaultLinesWithin = 5000.0

// linesNear: GET /v1/lines?number=5&near=<lat>,<lon>[&within=<metres>]:
// the lines called number (or by that friendly name) in every source, with
// a stop within the distance of the point (default 5 km, at most 50 km),
// nearest first. A town's line 5, not another town's of the same operator.
func (a *API) linesNear(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	number := strings.TrimSpace(q.Get("number"))
	if number == "" || len(number) > 16 {
		http.Error(w, "number= is required (at most 16 characters)", http.StatusBadRequest)
		return
	}
	lat, lon, ok := parsePoint(q.Get("near"))
	if !ok {
		http.Error(w, "near= must be <lat>,<lon>", http.StatusBadRequest)
		return
	}
	within := defaultLinesWithin
	if v := q.Get("within"); v != "" {
		m, err := strconv.ParseFloat(v, 64)
		if err != nil || m <= 0 || m > engine.MaxLinesWithin {
			http.Error(w, "within= must be metres, more than 0 and at most 50000", http.StatusBadRequest)
			return
		}
		within = m
	}
	// The sources whose stops come near enough.
	dLat := within / 110540
	dLon := within / (111320 * math.Max(0.05, math.Cos(lat*math.Pi/180)))
	box := engine.BBox{MinLat: lat - dLat, MinLon: lon - dLon, MaxLat: lat + dLat, MaxLon: lon + dLon}
	out := []engine.LineInfo{}
	for _, s := range a.Svc.Sources {
		if !s.Covers(box) {
			continue
		}
		a.Svc.Touch(s.Cfg.ID)
		out = append(out, s.LinesNear(number, lat, lon, within)...)
	}
	slices.SortStableFunc(out, func(x, y engine.LineInfo) int { return cmp.Compare(*x.Distance, *y.Distance) })
	writeJSON(w, r, out)
}

// line: GET /v1/lines/{line}: one line, its destinations with their stops
// and paths. A number that is several lines is not one: 404 (ask for the
// line by the id GET /v1/lines, a bus or a trip gives).
func (a *API) line(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("line")
	s := a.owner(id)
	if s == nil {
		http.Error(w, "no source covers line "+id, http.StatusNotFound)
		return
	}
	a.Svc.Touch(s.Cfg.ID)
	l, err := s.Line(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, r, l)
}

// shapeView: a path to draw, as MOTIS sends leg geometries.
type shapeView struct {
	ShapeID   string `json:"shapeId"`
	Points    string `json:"points"`    // encoded polyline
	Precision int    `json:"precision"` // of Points: 6
}

// shape: GET /v1/shapes/{shape}: a trip's or a destination's path,
// simplified (see gtfs.PathTolerance). It changes only with the timetable.
func (a *API) shape(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("shape")
	s := a.owner(id)
	if s == nil {
		http.Error(w, "no source covers shape "+id, http.StatusNotFound)
		return
	}
	p, ok := s.Path(id)
	if !ok {
		http.Error(w, "no shape "+id, http.StatusNotFound)
		return
	}
	writeJSON(w, r, shapeView{ShapeID: id, Points: p, Precision: 6})
}

// parsePoint reads "<lat>,<lon>".
func parsePoint(v string) (lat, lon float64, ok bool) {
	a, b, found := strings.Cut(v, ",")
	if !found {
		return 0, 0, false
	}
	lat, e1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
	lon, e2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
	if e1 != nil || e2 != nil || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return 0, 0, false
	}
	return lat, lon, true
}
