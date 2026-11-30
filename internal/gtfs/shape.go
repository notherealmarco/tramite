package gtfs

import (
	"archive/zip"
	"math"
	"sort"
	"strconv"
)

// Shape is a trip's path (shapes.txt), with each point's distance from the
// start in metres (measured here, whatever unit the feed uses).
type Shape struct {
	Lat, Lon []float32
	Dist     []float32
	raw      []float32 // shape_dist_traveled as in the feed, while loading
}

// Length of the shape in metres.
func (s *Shape) Length() float64 {
	if len(s.Dist) == 0 {
		return 0
	}
	return float64(s.Dist[len(s.Dist)-1])
}

func (f *Feed) loadShapes(file *zip.File) error {
	f.Shapes = map[string]*Shape{}
	if file == nil {
		return nil // no shapes: nothing can be placed along them
	}
	type pt struct {
		seq           int32
		lat, lon, raw float32
	}
	pts := map[string][]pt{}
	err := eachRow(file, func(r row) error {
		lat, e1 := strconv.ParseFloat(r.get("shape_pt_lat"), 64)
		lon, e2 := strconv.ParseFloat(r.get("shape_pt_lon"), 64)
		seq, e3 := strconv.Atoi(r.get("shape_pt_sequence"))
		if e1 != nil || e2 != nil || e3 != nil {
			return nil
		}
		raw, err := strconv.ParseFloat(r.get("shape_dist_traveled"), 64)
		if err != nil {
			raw = math.NaN()
		}
		id := r.get("shape_id")
		pts[id] = append(pts[id], pt{int32(seq), float32(lat), float32(lon), float32(raw)})
		return nil
	})
	if err != nil {
		return err
	}
	f.Shapes = make(map[string]*Shape, len(pts))
	for id, p := range pts {
		sort.Slice(p, func(a, b int) bool { return p[a].seq < p[b].seq })
		s := &Shape{Lat: make([]float32, len(p)), Lon: make([]float32, len(p)), Dist: make([]float32, len(p)),
			raw: make([]float32, len(p))}
		var cum float64
		for i, q := range p {
			if i > 0 {
				cum += meters(float64(p[i-1].lat), float64(p[i-1].lon), float64(q.lat), float64(q.lon))
			}
			s.Lat[i], s.Lon[i], s.Dist[i], s.raw[i] = q.lat, q.lon, float32(cum), q.raw
		}
		f.Shapes[id] = s
	}
	return nil
}

// stopDistToMetres turns each stop time's shape_dist_traveled (the feed's
// unit) into metres along its trip's shape, through the shape points' own
// shape_dist_traveled. Unknown when either is missing.
func (f *Feed) stopDistToMetres() {
	for ti := range f.Trips {
		t := &f.Trips[ti]
		if t.First < 0 {
			continue
		}
		sh := f.Shapes[t.Shape]
		for i := t.First; i < t.First+t.Count; i++ {
			d := f.StopDist[i]
			if sh == nil || math.IsNaN(float64(d)) {
				f.StopDist[i] = float32(math.NaN())
				continue
			}
			f.StopDist[i] = float32(sh.rawToMetres(float64(d)))
		}
	}
	for _, sh := range f.Shapes {
		sh.raw = nil
	}
}

func (s *Shape) rawToMetres(d float64) float64 {
	n := len(s.raw)
	if n == 0 || math.IsNaN(float64(s.raw[0])) || math.IsNaN(float64(s.raw[n-1])) {
		return math.NaN()
	}
	j := sort.Search(n, func(i int) bool { return float64(s.raw[i]) >= d })
	switch {
	case j == 0:
		return 0
	case j == n:
		return float64(s.Dist[n-1])
	}
	r0, r1 := float64(s.raw[j-1]), float64(s.raw[j])
	if math.IsNaN(r0) || math.IsNaN(r1) {
		return math.NaN()
	}
	u := 0.0
	if r1 > r0 {
		u = (d - r0) / (r1 - r0)
	}
	return float64(s.Dist[j-1]) + u*float64(s.Dist[j]-s.Dist[j-1])
}

// Project finds the point of the shape nearest to (lat, lon) among those
// between lo and hi metres from the start. It returns that point's distance
// from the start and how far (lat, lon) is from it, in metres.
func (s *Shape) Project(lat, lon, lo, hi float64) (along, off float64) {
	n := len(s.Dist)
	if n == 0 {
		return 0, math.Inf(1)
	}
	if n == 1 {
		return 0, meters(lat, lon, float64(s.Lat[0]), float64(s.Lon[0]))
	}
	i0 := sort.Search(n, func(i int) bool { return float64(s.Dist[i]) >= lo }) - 1
	i1 := sort.Search(n, func(i int) bool { return float64(s.Dist[i]) > hi })
	i0, i1 = max(i0, 0), min(i1, n-1)
	kx := 111320 * math.Cos(lat*math.Pi/180)
	const ky = 110540.0
	off = math.Inf(1)
	for i := i0; i < i1; i++ {
		ax, ay := (float64(s.Lon[i])-lon)*kx, (float64(s.Lat[i])-lat)*ky
		bx, by := (float64(s.Lon[i+1])-lon)*kx, (float64(s.Lat[i+1])-lat)*ky
		dx, dy := bx-ax, by-ay
		u := 0.0
		if l2 := dx*dx + dy*dy; l2 > 0 {
			u = math.Max(0, math.Min(1, -(ax*dx+ay*dy)/l2))
		}
		px, py := ax+u*dx, ay+u*dy
		if d := math.Hypot(px, py); d < off {
			off = d
			along = float64(s.Dist[i]) + u*float64(s.Dist[i+1]-s.Dist[i])
		}
	}
	return math.Max(lo, math.Min(hi, along)), off
}

// PointAt is the position at d metres from the start, and the direction
// of travel there (degrees clockwise from north).
func (s *Shape) PointAt(d float64) (lat, lon float64, bearing float32) {
	n := len(s.Dist)
	if n == 0 {
		return 0, 0, 0
	}
	if n == 1 {
		return float64(s.Lat[0]), float64(s.Lon[0]), 0
	}
	j := sort.Search(n, func(i int) bool { return float64(s.Dist[i]) >= d })
	j = max(1, min(j, n-1))
	a, b := j-1, j
	// Direction from a segment that has a length.
	for a > 0 && s.Lat[a] == s.Lat[b] && s.Lon[a] == s.Lon[b] {
		a--
	}
	u := 0.0
	if l := float64(s.Dist[j] - s.Dist[j-1]); l > 0 {
		u = math.Max(0, math.Min(1, (d-float64(s.Dist[j-1]))/l))
	}
	lat = float64(s.Lat[j-1]) + u*float64(s.Lat[j]-s.Lat[j-1])
	lon = float64(s.Lon[j-1]) + u*float64(s.Lon[j]-s.Lon[j-1])
	dx := float64(s.Lon[b]-s.Lon[a]) * math.Cos(lat*math.Pi/180)
	dy := float64(s.Lat[b] - s.Lat[a])
	brg := math.Atan2(dx, dy) * 180 / math.Pi
	if brg < 0 {
		brg += 360
	}
	return lat, lon, float32(brg)
}

// meters between two points (equirectangular: exact enough at city scale).
func meters(lat1, lon1, lat2, lon2 float64) float64 {
	kx := 111320 * math.Cos((lat1+lat2)/2*math.Pi/180)
	return math.Hypot((lon2-lon1)*kx, (lat2-lat1)*110540)
}
