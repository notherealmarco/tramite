package engine

import (
	"cmp"
	"hash/fnv"
	"math"
	"slices"
	"strconv"
	"strings"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
)

// Lines: what passengers see as one line, and where its trips go.
//
// A line is GTFS routes with one short name: all of them in the source, or
// with config.LineScope, those that belong together (Pisa's 5 and
// Florence's 5 are two lines). Its API id is "<prefix>_<number>" when the
// number is one line, "<prefix>_<number>@<route_id>" (the smallest route id
// of its routes) when the number is several. A "<prefix>_<number>" id
// always means every route with that number, as before lines existed.
//
// A destination is where trips of the line end: last stops within
// destinationMeters of each other are one. Two destinations are along each
// other when the usual path to one lies on the usual path to the other, in
// the same order (a short run that ends earlier on the way: a passenger
// going there can take either).

const (
	// destinationMeters: last stops this close are one destination (the
	// stops on either side of a terminus square).
	destinationMeters = 300
	// alongShare of the shorter path within alongMeters of the longer one,
	// in the same order: the two destinations are along each other.
	alongShare  = 0.85
	alongMeters = 50
	// coverMeters: a stop within this of another route's stop is on it
	// (LineScope.Cover).
	coverMeters = 50
)

type lineIndex struct {
	lines    []line
	byNumber map[string][]int32 // lowercased short name -> its lines
	// routeLine: each route's line (-1: a route without trips).
	routeLine []int32
	// tripPattern: each trip's stop pattern (-1: no stop times).
	tripPattern []int32
	patterns    []pattern
}

type line struct {
	id     string // API id without the prefix: "5" or "5@1324"
	number string // the short name, as the feed writes it
	routes []int32
	stops  []int32 // every stop its trips call at, sorted
	dests  []dest  // busiest first
	trips  int
}

type dest struct {
	stop    int32 // the stop most of its trips end at
	trips   int
	pattern int32 // the usual path there: the pattern with most trips
	along   []int32
}

// pattern: one sequence of stops of one route, and how many trips run it.
type pattern struct {
	route int32
	stops []int32
	trips int
	shape string // a shape_id its trips have
	dest  int32  // its destination in its route's line
}

// buildLines works out f's lines (see Lines).
func buildLines(f *gtfs.Feed, scope config.LineScope) *lineIndex {
	ix := &lineIndex{byNumber: map[string][]int32{}, routeLine: make([]int32, len(f.Routes)),
		tripPattern: make([]int32, len(f.Trips))}
	ix.buildPatterns(f)

	// Routes by number (and, with LineScope, route_type), then grouped.
	keyOf := func(r *gtfs.Route) string {
		k := strings.ToLower(r.Line())
		if scope.Enabled {
			k += "\x00" + strconv.Itoa(r.Type)
		}
		return k
	}
	byKey := map[string][]int32{}
	var keys []string
	hasTrips := make([]bool, len(f.Routes))
	for _, p := range ix.patterns {
		hasTrips[p.route] = true
	}
	for ri := range f.Routes {
		ix.routeLine[ri] = -1
		if !hasTrips[ri] {
			continue
		}
		k := keyOf(&f.Routes[ri])
		if byKey[k] == nil {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], int32(ri))
	}
	g := &grouper{f: f, ix: ix, scope: scope}
	groupsOf := map[string][][]int32{} // lowercased number -> its groups
	var numbers []string
	for _, k := range keys {
		routes := byKey[k]
		var groups [][]int32
		if scope.Enabled && len(routes) > 1 {
			groups = g.group(routes)
		} else {
			groups = [][]int32{routes}
		}
		n := strings.ToLower(f.Routes[routes[0]].Line())
		if groupsOf[n] == nil {
			numbers = append(numbers, n)
		}
		groupsOf[n] = append(groupsOf[n], groups...)
	}
	for _, n := range numbers {
		groups := groupsOf[n]
		for _, routes := range groups {
			l := line{number: f.Routes[routes[0]].Line(), routes: routes}
			l.id = l.number
			if len(groups) > 1 {
				smallest := f.Routes[routes[0]].ID
				for _, r := range routes[1:] {
					smallest = minString(smallest, f.Routes[r].ID)
				}
				l.id += "@" + smallest
			}
			li := int32(len(ix.lines))
			for _, r := range routes {
				ix.routeLine[r] = li
			}
			ix.lines = append(ix.lines, l)
			ix.byNumber[n] = append(ix.byNumber[n], li)
		}
	}
	byLine := make([][]int32, len(ix.lines)) // patterns per line
	for pi := range ix.patterns {
		li := ix.routeLine[ix.patterns[pi].route]
		byLine[li] = append(byLine[li], int32(pi))
	}
	for li := range ix.lines {
		ix.buildDestinations(f, &ix.lines[li], byLine[li])
	}
	return ix
}

func minString(a, b string) string {
	if b < a {
		return b
	}
	return a
}

// buildPatterns: the distinct stop sequences of each route.
func (ix *lineIndex) buildPatterns(f *gtfs.Feed) {
	byHash := map[uint64][]int32{}
	h := fnv.New64a()
	var buf [4]byte
	for ti := range f.Trips {
		ix.tripPattern[ti] = -1
		tr := &f.Trips[ti]
		sts := f.TripStops(int32(ti))
		if len(sts) == 0 {
			continue
		}
		h.Reset()
		put := func(v int32) {
			buf[0], buf[1], buf[2], buf[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
			h.Write(buf[:])
		}
		put(tr.Route)
		for _, st := range sts {
			put(st.Stop)
		}
		key := h.Sum64()
		found := int32(-1)
		for _, pi := range byHash[key] {
			p := &ix.patterns[pi]
			if p.route != tr.Route || len(p.stops) != len(sts) {
				continue
			}
			same := true
			for i, st := range sts {
				if p.stops[i] != st.Stop {
					same = false
					break
				}
			}
			if same {
				found = pi
				break
			}
		}
		if found < 0 {
			stops := make([]int32, len(sts))
			for i, st := range sts {
				stops[i] = st.Stop
			}
			found = int32(len(ix.patterns))
			ix.patterns = append(ix.patterns, pattern{route: tr.Route, stops: stops})
			byHash[key] = append(byHash[key], found)
		}
		p := &ix.patterns[found]
		p.trips++
		if p.shape == "" {
			p.shape = tr.Shape
		}
		ix.tripPattern[ti] = found
	}
}

// buildDestinations: where l's trips end, busiest first, and which are
// along which.
func (ix *lineIndex) buildDestinations(f *gtfs.Feed, l *line, pats []int32) {
	stops := map[int32]bool{}
	ends := map[int32]int{} // last stop -> trips ending there
	for _, pi := range pats {
		p := &ix.patterns[pi]
		l.trips += p.trips
		ends[p.stops[len(p.stops)-1]] += p.trips
		for _, s := range p.stops {
			stops[s] = true
		}
	}
	for s := range stops {
		l.stops = append(l.stops, s)
	}
	slices.Sort(l.stops)
	// Busiest last stop first: each joins the first destination near it.
	byTrips := make([]int32, 0, len(ends))
	for s := range ends {
		byTrips = append(byTrips, s)
	}
	slices.SortFunc(byTrips, func(a, b int32) int { return cmp.Or(ends[b]-ends[a], int(a-b)) })
	destOf := map[int32]int{}
	for _, s := range byTrips {
		joined := false
		for di := range l.dests {
			if stopMeters(f, s, l.dests[di].stop) <= destinationMeters {
				l.dests[di].trips += ends[s]
				destOf[s] = di
				joined = true
				break
			}
		}
		if !joined {
			destOf[s] = len(l.dests)
			l.dests = append(l.dests, dest{stop: s, trips: ends[s], pattern: -1})
		}
	}
	// Busiest destination first.
	order := make([]int, len(l.dests))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return l.dests[b].trips - l.dests[a].trips })
	newIdx := make([]int32, len(order))
	sorted := make([]dest, len(order))
	for to, from := range order {
		newIdx[from] = int32(to)
		sorted[to] = l.dests[from]
	}
	l.dests = sorted
	for _, pi := range pats {
		p := &ix.patterns[pi]
		di := newIdx[destOf[p.stops[len(p.stops)-1]]]
		p.dest = di
		d := &l.dests[di]
		if d.pattern < 0 || ix.patterns[d.pattern].trips < p.trips {
			d.pattern = pi
		}
	}
	for i := range l.dests {
		for j := i + 1; j < len(l.dests); j++ {
			if ix.alongEachOther(f, l.dests[i].pattern, l.dests[j].pattern) {
				l.dests[i].along = append(l.dests[i].along, int32(j))
				l.dests[j].along = append(l.dests[j].along, int32(i))
			}
		}
	}
}

// alongEachOther: the shorter of the two paths lies on the longer one, in
// the same order (see alongShare).
func (ix *lineIndex) alongEachOther(f *gtfs.Feed, a, b int32) bool {
	p, q := ix.patterns[a].stops, ix.patterns[b].stops
	if len(p) > len(q) {
		p, q = q, p
	}
	matched, up, down, last := 0, 0, 0, -1
	for _, s := range p {
		best, bestD := -1, math.Inf(1)
		for j, t := range q {
			if d := stopMeters(f, s, t); d <= alongMeters && d < bestD {
				best, bestD = j, d
			}
		}
		if best < 0 {
			continue
		}
		matched++
		if last >= 0 {
			switch {
			case best > last:
				up++
			case best < last:
				down++
			}
		}
		last = best
	}
	return matched >= 2 && up > down && float64(matched) >= alongShare*float64(len(p))
}

func stopMeters(f *gtfs.Feed, a, b int32) float64 {
	sa, sb := &f.Stops[a], &f.Stops[b]
	return planeMeters(sa.Lat, sa.Lon, sb.Lat, sb.Lon)
}

// planeMeters: equirectangular distance, exact enough at a town's scale.
func planeMeters(lat1, lon1, lat2, lon2 float64) float64 {
	kx := 111320 * math.Cos((lat1+lat2)/2*math.Pi/180)
	return math.Hypot((lon2-lon1)*kx, (lat2-lat1)*110540)
}

// grouper splits the routes of one number into lines (config.LineScope).
type grouper struct {
	f     *gtfs.Feed
	ix    *lineIndex
	scope config.LineScope
	stops map[int32][]int32    // route -> its stops
	ends  map[int32][2]int32   // route -> its main ends
	grids map[gridKey]stopGrid // route and cell size -> its stops by cell
}

type gridKey struct {
	route int32
	cell  float64
}

type stopGrid map[[2]int32][]int32

func (g *grouper) group(routes []int32) [][]int32 {
	g.prepare(routes)
	parent := make([]int, len(routes))
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	for i := range routes {
		for j := i + 1; j < len(routes); j++ {
			if find(i) != find(j) && g.oneLine(routes[i], routes[j]) {
				parent[find(i)] = find(j)
			}
		}
	}
	byRoot := map[int][]int32{}
	var roots []int
	for i, r := range routes {
		root := find(i)
		if byRoot[root] == nil {
			roots = append(roots, root)
		}
		byRoot[root] = append(byRoot[root], r)
	}
	out := make([][]int32, 0, len(roots))
	for _, root := range roots {
		out = append(out, byRoot[root])
	}
	return out
}

// prepare: the stops and main ends of each route.
func (g *grouper) prepare(routes []int32) {
	g.stops, g.ends, g.grids = map[int32][]int32{}, map[int32][2]int32{}, map[gridKey]stopGrid{}
	want := map[int32]bool{}
	for _, r := range routes {
		want[r] = true
	}
	seen := map[int32]map[int32]bool{}
	endTrips := map[int32]map[[2]int32]int{}
	for i := range g.ix.patterns {
		p := &g.ix.patterns[i]
		if !want[p.route] {
			continue
		}
		if seen[p.route] == nil {
			seen[p.route], endTrips[p.route] = map[int32]bool{}, map[[2]int32]int{}
		}
		for _, s := range p.stops {
			if !seen[p.route][s] {
				seen[p.route][s] = true
				g.stops[p.route] = append(g.stops[p.route], s)
			}
		}
		a, b := p.stops[0], p.stops[len(p.stops)-1]
		if b < a {
			a, b = b, a
		}
		endTrips[p.route][[2]int32{a, b}] += p.trips
	}
	for r, et := range endTrips {
		var best [2]int32
		bestN := -1
		for e, n := range et {
			if n > bestN || (n == bestN && (e[0] < best[0] || (e[0] == best[0] && e[1] < best[1]))) {
				best, bestN = e, n
			}
		}
		g.ends[r] = best
	}
}

// oneLine: routes a and b (same number) are one line (config.LineScope).
func (g *grouper) oneLine(a, b int32) bool {
	f, sc := g.f, g.scope
	ea, eb := g.ends[a], g.ends[b]
	near := func(x, y int32) bool { return stopMeters(f, x, y) <= sc.SameEndsMeters }
	if (near(ea[0], eb[0]) && near(ea[1], eb[1])) || (near(ea[0], eb[1]) && near(ea[1], eb[0])) {
		return true
	}
	if f.Routes[a].Agency == f.Routes[b].Agency {
		return g.within(a, b, sc.SameAgencyApartMeters) > 0
	}
	short, long := a, b
	if len(g.stops[b]) < len(g.stops[a]) {
		short, long = b, a
	}
	return float64(g.within(short, long, coverMeters)) >= sc.Cover*float64(len(g.stops[short]))
}

// within: how many of a's stops are within m of one of b's.
func (g *grouper) within(a, b int32, m float64) int {
	grid := g.grid(b, m)
	n := 0
	for _, s := range g.stops[a] {
		st := &g.f.Stops[s]
		c := cellOf(st.Lat, st.Lon, m)
		// A cell is m wide in latitude, m * cos(lat) in longitude.
		reach := int32(math.Ceil(1 / math.Max(0.05, math.Cos(st.Lat*math.Pi/180))))
		found := false
		for dx := int32(-1); dx <= 1 && !found; dx++ {
			for dy := -reach; dy <= reach && !found; dy++ {
				for _, t := range grid[[2]int32{c[0] + dx, c[1] + dy}] {
					if stopMeters(g.f, s, t) <= m {
						found = true
						break
					}
				}
			}
		}
		if found {
			n++
		}
	}
	return n
}

func (g *grouper) grid(r int32, m float64) stopGrid {
	k := gridKey{r, m}
	if grid, ok := g.grids[k]; ok {
		return grid
	}
	grid := stopGrid{}
	for _, s := range g.stops[r] {
		st := &g.f.Stops[s]
		c := cellOf(st.Lat, st.Lon, m)
		grid[c] = append(grid[c], s)
	}
	g.grids[k] = grid
	return grid
}

// cellOf: the grid cell of a point: m metres tall, m * cos(lat) metres wide
// (the same degrees of longitude everywhere, so cells line up).
func cellOf(lat, lon, m float64) [2]int32 {
	return [2]int32{int32(math.Floor(lat * 110540 / m)), int32(math.Floor(lon * 111320 / m))}
}
