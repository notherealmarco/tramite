package gtfs

import (
	"archive/zip"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Path is a shape for drawing: points as microdegrees, lat and lon
// interleaved, simplified (see PathTolerance). A path is what a client
// draws a trip's route with; Shape (full, with distances) is what buses
// are placed along.
type Path []int32

// PathTolerance: a simplified path is nowhere further than this from the
// feed's shape, in metres. Shapes often have a point every few metres, on
// straight roads too; at this tolerance the line on a map looks the same
// with 5-10 times fewer points.
const PathTolerance = 3.0

// Len is the number of points.
func (p Path) Len() int { return len(p) / 2 }

// At is point i in degrees.
func (p Path) At(i int) (lat, lon float64) { return float64(p[2*i]) / 1e6, float64(p[2*i+1]) / 1e6 }

// Encode is the path as an encoded polyline (Google's format) at
// precision 6, as MOTIS sends leg geometries.
func (p Path) Encode() string {
	var b strings.Builder
	var plat, plon int32
	put := func(v int32) {
		u := uint32(v) << 1
		if v < 0 {
			u = ^u
		}
		for u >= 0x20 {
			b.WriteByte(byte(0x20|(u&0x1f)) + 63)
			u >>= 5
		}
		b.WriteByte(byte(u) + 63)
	}
	for i := 0; i < len(p); i += 2 {
		put(p[i] - plat)
		put(p[i+1] - plon)
		plat, plon = p[i], p[i+1]
	}
	return b.String()
}

type pathPt struct {
	seq      int32
	lat, lon int32 // microdegrees
}

// loadPaths reads shapes.txt into simplified paths, one shape at a time
// (shapes.txt is usually grouped by shape): a shape's points are simplified
// as soon as the next shape starts, so the whole file is never held. A
// shape whose points come in several runs is simplified again with the
// points of each new run.
func (f *Feed) loadPaths(file *zip.File) error {
	f.Paths = map[string]Path{}
	if file == nil {
		return nil
	}
	done := map[string][]pathPt{} // simplified so far
	var cur string
	var pts []pathPt
	flush := func() {
		if cur == "" {
			return
		}
		done[cur] = simplifyPts(append(done[cur], pts...))
		pts = pts[:0]
	}
	err := eachRow(file, func(r row) error {
		lat, e1 := strconv.ParseFloat(r.get("shape_pt_lat"), 64)
		lon, e2 := strconv.ParseFloat(r.get("shape_pt_lon"), 64)
		seq, e3 := strconv.Atoi(r.get("shape_pt_sequence"))
		if e1 != nil || e2 != nil || e3 != nil {
			return nil
		}
		if id := r.get("shape_id"); id != cur {
			flush()
			cur = id
		}
		pts = append(pts, pathPt{int32(seq), int32(math.Round(lat * 1e6)), int32(math.Round(lon * 1e6))})
		return nil
	})
	if err != nil {
		return err
	}
	flush()
	for id, p := range done {
		out := make(Path, 0, 2*len(p))
		for _, q := range p {
			out = append(out, q.lat, q.lon)
		}
		f.Paths[id] = out
	}
	return nil
}

// pathsFromShapes: the paths of shapes already loaded in full.
func (f *Feed) pathsFromShapes() {
	f.Paths = make(map[string]Path, len(f.Shapes))
	for id, s := range f.Shapes {
		p := make([]pathPt, len(s.Lat))
		for i := range s.Lat {
			p[i] = pathPt{int32(i), int32(math.Round(float64(s.Lat[i]) * 1e6)), int32(math.Round(float64(s.Lon[i]) * 1e6))}
		}
		p = simplifyPts(p)
		out := make(Path, 0, 2*len(p))
		for _, q := range p {
			out = append(out, q.lat, q.lon)
		}
		f.Paths[id] = out
	}
}

// simplifyPts sorts points by sequence and keeps those needed for the line
// to stay within PathTolerance of all of them (Douglas-Peucker). Returns a
// new, exactly sized slice.
func simplifyPts(p []pathPt) []pathPt {
	slices.SortStableFunc(p, func(a, b pathPt) int { return int(a.seq) - int(b.seq) })
	n := len(p)
	if n <= 2 {
		return slices.Clone(p)
	}
	// Planar metres around the first point (fine at a route's scale).
	kx := 111320 * math.Cos(float64(p[0].lat)/1e6*math.Pi/180) / 1e6
	const ky = 110540.0 / 1e6
	x := func(i int) float64 { return float64(p[i].lon-p[0].lon) * kx }
	y := func(i int) float64 { return float64(p[i].lat-p[0].lat) * ky }
	keep := make([]bool, n)
	keep[0], keep[n-1] = true, true
	stack := [][2]int{{0, n - 1}}
	for len(stack) > 0 {
		a, b := stack[len(stack)-1][0], stack[len(stack)-1][1]
		stack = stack[:len(stack)-1]
		if b-a < 2 {
			continue
		}
		ax, ay, bx, by := x(a), y(a), x(b), y(b)
		dx, dy := bx-ax, by-ay
		l2 := dx*dx + dy*dy
		far, at := -1.0, -1
		for i := a + 1; i < b; i++ {
			px, py := x(i)-ax, y(i)-ay
			var d float64
			if l2 == 0 {
				d = math.Hypot(px, py)
			} else {
				u := math.Max(0, math.Min(1, (px*dx+py*dy)/l2))
				d = math.Hypot(px-u*dx, py-u*dy)
			}
			if d > far {
				far, at = d, i
			}
		}
		if far > PathTolerance {
			keep[at] = true
			stack = append(stack, [2]int{a, at}, [2]int{at, b})
		}
	}
	out := make([]pathPt, 0, n/4+2)
	for i, k := range keep {
		if k {
			out = append(out, p[i])
		}
	}
	return slices.Clip(out)
}
