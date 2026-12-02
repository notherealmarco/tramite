package engine

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

// Position estimate (config position_estimate). A bus's GPS fix is about a
// minute old when it reaches us (Rome: ~40 s at publication, then the feed
// keeps it until the next fix). We take the fix at its own timestamp, at
// its place along the trip's shape, and move it on for the time since,
// stop to stop, at the pace buses keep between those stops:
//
//  1. the last recent_buses buses (any line) between the same two stops
//     within recent_window: median;
//  2. else the median on previous days at that hour (then at any hour);
//  3. else the bus's own speed over its last fixes.
//
// The paces come from the fixes themselves: each time a bus's fixes
// straddle a stop we know when it passed it, and two consecutive stops give
// a stop-to-stop time. Replayed on Rome's feeds (Nov 2026) this put buses
// 77 m from where they were (median) instead of 248 m.
//
// Not moved (shown as in the feed): a fix off the shape (detour, wrong
// trip), a bus still within terminus_m of its first stop (waiting there),
// a fix older than max_age.

const (
	maxFixes    = 5    // fixes kept per bus, for its own speed
	trackGap    = 180  // s: after a longer gap, find the bus from its current stop again
	paceMax     = 1800 // s: stop-to-stop times beyond this are not paces
	maxSpeed    = 20.0 // m/s, for a bus's own speed
	minOwnSpeed = 0.3  // m/s: below this the bus is not moving
)

type trackFix struct {
	ts int64
	s  float64 // metres along the shape
}

// track follows one bus along one run.
type track struct {
	td       TripDay
	fixes    []trackFix // last on-route fixes, oldest first
	lastTS   int64      // the last fix seen, on the route or not
	offRoute bool       // the last fix was off the route
	// The last stop passage timed: stop index and when.
	passK  int
	passT  float64
	passOK bool
}

func (t *track) last() trackFix { return t.fixes[len(t.fixes)-1] }

// pair is two consecutive stops (feed ids). A departure from the first
// stop of a trip is a pair of its own ("^" before the stop): it starts
// terminus_m from the stop, after the wait there.
type pair struct{ a, b string }

type paceSample struct {
	end int64   // when the bus reached b
	dt  float32 // seconds from a to b
}

type daySample struct {
	pair int32
	hour uint8
	dt   uint16
}

// paces are stop-to-stop times: recent ones, today's (saved for later
// days) and the usual ones per hour from previous days.
type paces struct {
	recent map[pair][]paceSample
	day    int // yyyymmdd of today
	today  []daySample
	ids    map[pair]int32
	pairs  []pair
	// hist: median per hour of the day, [24] at any hour; NaN none.
	hist     map[pair]*[25]float32
	lastSave time.Time
	// Dwell per stop (dwell.go): today's sums and the days before's.
	dwToday map[dwellKey]*dwellSum
	dwHist  map[dwellKey]dwellSum
}

func newPaces() *paces {
	return &paces{recent: map[pair][]paceSample{}, ids: map[pair]int32{}, hist: map[pair]*[25]float32{},
		dwToday: map[dwellKey]*dwellSum{}}
}

func (s *Source) estimating() bool { return s.Cfg.PositionEstimate.Enabled }

// tripGeometry: a trip's shape and where its stops are along it; nil when
// unknown (no shape, or a stop without shape_dist_traveled).
func (s *Source) tripGeometry(trip int32) (*gtfs.Shape, []float32) {
	f := s.st.feed
	tr := &f.Trips[trip]
	sh := f.Shapes[tr.Shape]
	if sh == nil || tr.First < 0 || len(f.StopDist) != len(f.StopTimes) {
		return nil, nil
	}
	d := f.StopDist[tr.First : tr.First+tr.Count]
	for i, x := range d {
		if math.IsNaN(float64(x)) || (i > 0 && x < d[i-1]) {
			return nil, nil
		}
	}
	return sh, d
}

// segStart: where timing between stop k and k+1 starts (past the wait at
// the first stop).
func (s *Source) segStart(dist []float32, k int) float64 {
	if k == 0 {
		return float64(dist[0]) + s.Cfg.PositionEstimate.TerminusMeters
	}
	return float64(dist[k])
}

func (s *Source) segPair(trip int32, k int) pair {
	f := s.st.feed
	sts := f.TripStops(trip)
	p := pair{f.Stops[sts[k].Stop].ID, f.Stops[sts[k+1].Stop].ID}
	if k == 0 {
		p.a = "^" + p.a
	}
	return p
}

// trackVehicles takes the new fixes of a vehicle feed: places each on its
// trip's shape and times the stops it passed. Called with the lock held,
// after applyVehicles.
func (s *Source) trackVehicles() {
	if !s.estimating() || s.st.feed == nil {
		return
	}
	if s.st.tracks == nil {
		s.st.tracks = map[string]*track{}
	}
	cfg := s.Cfg.PositionEstimate
	for key := range s.st.tracks {
		if _, ok := s.st.vehOf[key]; !ok {
			delete(s.st.tracks, key)
		} else if v := s.st.vehicles[key]; v == nil || !v.HasPos {
			delete(s.st.tracks, key)
		}
	}
	for key, td := range s.st.vehOf {
		v := s.st.vehicles[key]
		if v == nil || !v.HasPos || v.Timestamp.IsZero() {
			continue
		}
		sh, dist := s.tripGeometry(td.Trip)
		if sh == nil {
			delete(s.st.tracks, key)
			continue
		}
		tr := s.st.tracks[key]
		if tr == nil || tr.td != td {
			tr = &track{td: td}
			s.st.tracks[key] = tr
		}
		ts := v.Timestamp.Unix()
		if ts <= tr.lastTS {
			continue // the same fix again
		}
		tr.lastTS = ts
		var lo, hi float64
		if n := len(tr.fixes); n > 0 && ts-tr.last().ts <= trackGap {
			// Buses go forward: not back, and not further than a fast bus.
			lo, hi = tr.last().s-150, tr.last().s+3000
		} else {
			// Near its current stop: on a circular line the start and the
			// end are the same place.
			lo, hi = s.seqWindow(td.Trip, v.Seq, dist)
			tr.fixes, tr.passOK = nil, false
		}
		if s.waitingAtStart(td.Trip, v) {
			// Pinned to the first stop: around a terminus the shape often
			// loops back past it, and a parked bus's GPS wanders onto
			// later parts of it.
			tr.offRoute, tr.passOK = false, false
			tr.fixes = []trackFix{{ts, float64(dist[0])}}
			continue
		}
		along, off := sh.Project(v.Lat, v.Lon, lo, hi)
		if off > cfg.OffRouteMeters {
			tr.offRoute = true
			continue
		}
		tr.offRoute = false
		if n := len(tr.fixes); n > 0 {
			prev := tr.last()
			along = math.Max(along, prev.s)
			if gap := ts - prev.ts; gap > int64(cfg.MaxFixGap.Seconds()) {
				tr.passOK = false
			} else {
				if cfg.DwellPerStop {
					// Each fix stands for half the time to the next and
					// from the one before.
					s.learnDwellTime(td.Trip, dist, prev.s, prev.ts, float64(gap)/2)
					s.learnDwellTime(td.Trip, dist, along, ts, float64(gap)/2)
				}
				if along > prev.s {
					s.timePassages(tr, dist, prev, trackFix{ts, along})
				}
			}
		}
		tr.fixes = append(tr.fixes, trackFix{ts, along})
		if len(tr.fixes) > maxFixes {
			tr.fixes = tr.fixes[1:]
		}
	}
	s.maybeSavePaces()
}

// waitingAtStart: the feed says the bus is at its trip's first stop and its
// fix is within terminus_m of it.
func (s *Source) waitingAtStart(trip int32, v *live.Vehicle) bool {
	f := s.st.feed
	first := f.StopTimes[f.Trips[trip].First]
	if v.Seq == 0 || v.Seq != first.Seq {
		return false
	}
	st := &f.Stops[first.Stop]
	return distanceMeters(v.Lat, v.Lon, st.Lat, st.Lon) <= s.Cfg.PositionEstimate.TerminusMeters
}

// seqWindow: the stretch of the shape between the stop before the bus's
// current stop and that stop (the whole shape when unknown).
func (s *Source) seqWindow(trip int32, seq int32, dist []float32) (float64, float64) {
	sts := s.st.feed.TripStops(trip)
	for i := range sts {
		if sts[i].Seq == seq && seq != 0 {
			lo := float64(dist[max(i-1, 0)]) - 100
			return lo, float64(dist[i]) + 100
		}
	}
	return math.Inf(-1), math.Inf(1)
}

// timePassages: the stops (or the departure point past the first stop)
// between two fixes were passed at interpolated times; each passage right
// after the one before gives a pace.
func (s *Source) timePassages(tr *track, dist []float32, a, b trackFix) {
	for k := range len(dist) - 1 {
		start := s.segStart(dist, k)
		if start <= a.s || start > b.s {
			continue
		}
		t := float64(a.ts) + (start-a.s)/(b.s-a.s)*float64(b.ts-a.ts)
		if s.Cfg.PositionEstimate.DwellPerStop {
			s.learnDwellPassage(tr.td.Trip, dist, k, int64(t))
		}
		if tr.passOK && tr.passK == k-1 {
			s.addPace(s.segPair(tr.td.Trip, k-1), int64(t), t-tr.passT)
		}
		tr.passK, tr.passT, tr.passOK = k, t, true
	}
	// Reaching the last stop ends the last segment.
	k := len(dist) - 1
	if end := float64(dist[k]); end > a.s && end <= b.s {
		t := float64(a.ts) + (end-a.s)/(b.s-a.s)*float64(b.ts-a.ts)
		if tr.passOK && tr.passK == k-1 {
			s.addPace(s.segPair(tr.td.Trip, k-1), int64(t), t-tr.passT)
		}
		tr.passOK = false
	}
}

func (s *Source) addPace(p pair, end int64, dt float64) {
	if dt <= 0 || dt > paceMax {
		return
	}
	ps := s.st.paces
	n := s.Cfg.PositionEstimate.RecentBuses
	r := append(ps.recent[p], paceSample{end, float32(dt)})
	if len(r) > n {
		r = r[len(r)-n:]
	}
	ps.recent[p] = r
	f := s.st.feed
	at := time.Unix(end, 0)
	day := f.DateOf(at, 0)
	if day != ps.day {
		s.rollDay(day)
	}
	id, ok := ps.ids[p]
	if !ok {
		id = int32(len(ps.pairs))
		ps.ids[p] = id
		ps.pairs = append(ps.pairs, p)
	}
	ps.today = append(ps.today, daySample{id, uint8(at.In(f.Location).Hour()), uint16(dt)})
}

// pace: seconds from stop k to k+1 of the trip for a bus there at now.
// own is the bus's own speed (m/s, 0 unknown); NaN when nothing is known.
func (s *Source) pace(trip int32, k int, length float64, now time.Time, own float64) float64 {
	ps := s.st.paces
	p := s.segPair(trip, k)
	cfg := s.Cfg.PositionEstimate
	since := now.Add(-cfg.RecentWindow.Duration).Unix()
	var recent []float64
	for _, x := range ps.recent[p] {
		if x.end >= since && x.end <= now.Unix() {
			recent = append(recent, float64(x.dt))
		}
	}
	if len(recent) > 0 {
		return median(recent)
	}
	if h := ps.hist[p]; h != nil {
		hour := now.In(s.st.feed.Location).Hour()
		if v := h[hour]; !math.IsNaN(float64(v)) {
			return float64(v)
		}
		if v := h[24]; !math.IsNaN(float64(v)) {
			return float64(v)
		}
	}
	if own >= minOwnSpeed {
		return length / own
	}
	return math.NaN()
}

// estimate: where bus key should be now; ok false to show it as in the feed.
func (s *Source) estimate(key string, v *live.Vehicle, now time.Time) (lat, lon float64, bearing float32, ok bool) {
	if !s.estimating() || s.st.feed == nil || !v.HasPos {
		return 0, 0, 0, false
	}
	tr := s.st.tracks[key]
	td, known := s.vehOfAt(now)[key]
	if tr == nil || !known || tr.td != td || tr.offRoute || len(tr.fixes) == 0 || tr.lastTS != v.Timestamp.Unix() {
		return 0, 0, 0, false
	}
	cfg := s.Cfg.PositionEstimate
	sh, dist := s.tripGeometry(td.Trip)
	if sh == nil {
		return 0, 0, 0, false
	}
	fx := tr.last()
	age := now.Sub(time.Unix(fx.ts, 0)).Seconds()
	if age > cfg.MaxAge.Seconds() {
		return 0, 0, 0, false
	}
	if fx.s <= s.segStart(dist, 0) {
		return 0, 0, 0, false // waiting at the first stop
	}
	own := 0.0
	if first := tr.fixes[0]; fx.ts > first.ts {
		own = math.Min(maxSpeed, (fx.s-first.s)/float64(fx.ts-first.ts))
	}
	pos := fx.s
	left := math.Max(age, 0)
	k := 0
	for k+1 < len(dist) && float64(dist[k+1]) <= pos {
		k++
	}
	if cfg.Dwell.Duration > 0 || cfg.DwellPerStop {
		// A fix at a stop on the way: the bus is standing there, on average
		// half way through its dwell.
		for _, j := range []int{k, k + 1} {
			if j > 0 && j < len(dist)-1 && math.Abs(pos-float64(dist[j])) <= cfg.StopRadiusMeters {
				pos, k = float64(dist[j]), j
				left -= math.Min(left, s.dwellAt(td.Trip, j, now)/2)
				break
			}
		}
	}
	for left > 0 && k+1 < len(dist) {
		start, end := s.segStart(dist, k), float64(dist[k+1])
		if end <= start {
			k++
			continue
		}
		tt := s.pace(td.Trip, k, end-start, now, own)
		if math.IsNaN(tt) {
			break // nothing to go by: stays where it was seen
		}
		// Standing at stop k+1 (not the last) takes part of the time.
		stand := 0.0
		if k+2 < len(dist) {
			stand = math.Min(s.dwellAt(td.Trip, k+1, now), tt/2)
		}
		speed := (end - start) / math.Max(tt-stand, 5)
		need := (end - pos) / speed
		if left <= need {
			pos += speed * left
			left = 0
		} else {
			left -= need
			pos = end
			k++
			left -= math.Min(left, stand)
		}
	}
	pos = math.Min(pos, float64(dist[len(dist)-1]))
	lat, lon, bearing = sh.PointAt(pos)
	return lat, lon, bearing, true
}

func median(x []float64) float64 {
	slices.Sort(x)
	n := len(x)
	if n%2 == 1 {
		return x[n/2]
	}
	return (x[n/2-1] + x[n/2]) / 2
}

// History on disk: data_dir/state/<source>/paces/<yyyymmdd>.tsv.gz, one
// line per pace: stop a, stop b, hour, seconds.

func (s *Source) paceDir() string {
	if s.StateDir == "" {
		return ""
	}
	return filepath.Join(s.StateDir, "paces")
}

// rollDay starts a new day: saves the one ending and recomputes the usual
// paces from the days kept (in the background: it reads files).
func (s *Source) rollDay(day int) {
	ps := s.st.paces
	if ps.day != 0 {
		s.savePaces(true)
		s.saveDwell(true)
	}
	old := ps.day
	ps.day, ps.today, ps.ids, ps.pairs = day, nil, map[pair]int32{}, nil
	ps.dwToday = map[dwellKey]*dwellSum{}
	if old == 0 {
		s.loadToday(day) // saved before a restart
		s.loadDwellToday(day)
	}
	go s.reloadHistory(day)
}

// maybeSavePaces writes today's paces every 10 minutes.
func (s *Source) maybeSavePaces() {
	ps := s.st.paces
	if ps.day == 0 || time.Since(ps.lastSave) < 10*time.Minute {
		return
	}
	s.savePaces(false)
	s.saveDwell(false)
}

// savePaces writes today's paces (a copy, in the background unless sync).
func (s *Source) savePaces(wait bool) {
	ps := s.st.paces
	dir := s.paceDir()
	ps.lastSave = time.Now()
	if dir == "" || len(ps.today) == 0 {
		return
	}
	today, pairs := slices.Clone(ps.today), slices.Clone(ps.pairs)
	path := filepath.Join(dir, strconv.Itoa(ps.day)+".tsv.gz")
	write := func() {
		s.paceIO.Lock()
		defer s.paceIO.Unlock()
		if err := writePaces(path, today, pairs); err != nil && s.Log != nil {
			s.Log.Warn("saving paces failed", "err", err)
		}
	}
	if wait {
		write()
	} else {
		go write()
	}
}

func writePaces(path string, samples []daySample, pairs []pair) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	w := bufio.NewWriter(zw)
	for _, x := range samples {
		p := pairs[x.pair]
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\n", p.a, p.b, x.hour, x.dt)
	}
	err = w.Flush()
	if e := zw.Close(); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func readPaces(path string, fn func(p pair, hour int, dt int)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		x := strings.Split(sc.Text(), "\t")
		if len(x) != 4 {
			continue
		}
		h, e1 := strconv.Atoi(x[2])
		dt, e2 := strconv.Atoi(x[3])
		if e1 != nil || e2 != nil || h < 0 || h > 23 {
			continue
		}
		fn(pair{x[0], x[1]}, h, dt)
	}
	return sc.Err()
}

// loadToday picks up today's paces saved before a restart.
func (s *Source) loadToday(day int) {
	dir := s.paceDir()
	if dir == "" {
		return
	}
	ps := s.st.paces
	readPaces(filepath.Join(dir, strconv.Itoa(day)+".tsv.gz"), func(p pair, hour, dt int) {
		id, ok := ps.ids[p]
		if !ok {
			id = int32(len(ps.pairs))
			ps.ids[p] = id
			ps.pairs = append(ps.pairs, p)
		}
		ps.today = append(ps.today, daySample{id, uint8(hour), uint16(dt)})
	})
}

// reloadHistory computes the usual paces from the history_days days before
// day, drops older files and swaps the result in.
func (s *Source) reloadHistory(day int) {
	hist := s.readHistory(day)
	s.paceIO.Lock()
	dw := s.readDwellHistory(day)
	s.paceIO.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.paces != nil {
		s.st.paces.hist, s.st.paces.dwHist = hist, dw
	}
}

func (s *Source) readHistory(day int) map[pair]*[25]float32 {
	hist := map[pair]*[25]float32{}
	dir := s.paceDir()
	if dir == "" {
		return hist
	}
	s.paceIO.Lock()
	defer s.paceIO.Unlock()
	keep := s.Cfg.PositionEstimate.HistoryDays
	d0 := time.Date(day/10000, time.Month(day%10000/100), day%100, 12, 0, 0, 0, time.UTC)
	wanted := map[string]bool{}
	samples := map[pair]*[25][]float64{}
	for i := 1; i <= keep; i++ {
		d := d0.AddDate(0, 0, -i)
		name := d.Format("20060102") + ".tsv.gz"
		wanted[name] = true
		readPaces(filepath.Join(dir, name), func(p pair, hour, dt int) {
			x := samples[p]
			if x == nil {
				x = &[25][]float64{}
				samples[p] = x
			}
			x[hour] = append(x[hour], float64(dt))
			x[24] = append(x[24], float64(dt))
		})
	}
	for p, x := range samples {
		var h [25]float32
		for i := range h {
			h[i] = float32(math.NaN())
			if len(x[i]) > 0 {
				h[i] = float32(median(x[i]))
			}
		}
		hist[p] = &h
	}
	// Older days are no longer needed.
	today := strconv.Itoa(day) + ".tsv.gz"
	if es, err := os.ReadDir(dir); err == nil {
		for _, e := range es {
			if n := e.Name(); strings.HasSuffix(n, ".tsv.gz") && !wanted[n] && n != today {
				os.Remove(filepath.Join(dir, n))
			}
		}
	}
	return hist
}
