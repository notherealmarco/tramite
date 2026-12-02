package engine

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Dwell per stop (position_estimate.dwell_per_stop): how long buses stand
// at each stop, by time of day, learned from the fixes.
//
// Fixes come on a timer, so the time a bus spends at a place shows in how
// many of its fixes fall there: each fix stands for half the time since the
// fix before and half the time to the next (consecutive fixes at most
// max_fix_gap apart). Summed over many passages, the time within dwellNear of a
// stop, less what the same stretch takes at the pace 60-100 m around it,
// is what the stop costs: standing, slowing down, pulling away. Measured on
// Rome's feeds (26 Nov-1 Dec 2026): a stop's value learned on some days was
// within 4 s of the one measured on others (a single value for all stops:
// 10 s), from about 0 s to 25 s depending on the stop.
//
// A stop with few passages is drawn towards position_estimate.dwell:
// passages / (passages + dwell_prior_passages) of its own value.
//
// Replayed on Rome's 1 Dec 2026 (5 days of history, scored at the times of
// real fixes): median 82 m from the bus instead of 85 m without a dwell,
// 56 m instead of 78 m for a bus at a stop; about the same as a fixed 15 s
// overall, but a bus stands long only where buses do.

const (
	dwellNear     = 30.0  // m: the stop itself
	dwellRefFrom  = 60.0  // m: the stretches before and after it at the
	dwellRefTo    = 100.0 // pace around it
	dwellRefRatio = (2 * dwellNear) / (2 * (dwellRefTo - dwellRefFrom))
)

// dwellBands: time of day bands (hours, Rome time of the source).
var dwellBands = [...]int{0, 6, 10, 16, 20}

func dwellBand(hour int) uint8 {
	b := 0
	for i, h := range dwellBands {
		if hour >= h {
			b = i
		}
	}
	return uint8(b)
}

type dwellKey struct {
	stop string // feed stop id
	band uint8
}

// dwellSum: seconds of fixes near the stop and in the stretches around it,
// and the passages they come from.
type dwellSum struct {
	near, ref float64
	n         int
}

func (d *dwellSum) add(x dwellSum) { d.near, d.ref, d.n = d.near+x.near, d.ref+x.ref, d.n+x.n }

// dwellStop: whether stop k of a trip can be timed: on the way (not the
// first or last), with no other stop within dwellRefTo, clear of the wait
// at the first stop.
func (s *Source) dwellStop(dist []float32, k int) bool {
	if k < 1 || k >= len(dist)-1 {
		return false
	}
	c := float64(dist[k])
	return c-float64(dist[k-1]) >= dwellRefTo && float64(dist[k+1])-c >= dwellRefTo &&
		c-dwellRefTo >= s.segStart(dist, 0)
}

// learnDwellTime: secs of a bus at along (metres on the trip) at t.
func (s *Source) learnDwellTime(trip int32, dist []float32, along float64, t int64, secs float64) {
	k := nearestStop(dist, along)
	if k < 0 || !s.dwellStop(dist, k) {
		return
	}
	d := math.Abs(along - float64(dist[k]))
	var x dwellSum
	switch {
	case d <= dwellNear:
		x.near = secs
	case d >= dwellRefFrom && d < dwellRefTo:
		x.ref = secs
	default:
		return
	}
	s.addDwell(trip, k, t, x)
}

// learnDwellPassage: a bus passed stop k at t.
func (s *Source) learnDwellPassage(trip int32, dist []float32, k int, t int64) {
	if s.dwellStop(dist, k) {
		s.addDwell(trip, k, t, dwellSum{n: 1})
	}
}

func (s *Source) addDwell(trip int32, k int, t int64, x dwellSum) {
	f := s.st.feed
	ps := s.st.paces
	at := time.Unix(t, 0)
	if day := f.DateOf(at, 0); day != ps.day {
		s.rollDay(day)
	}
	key := dwellKey{f.Stops[f.TripStops(trip)[k].Stop].ID, dwellBand(at.In(f.Location).Hour())}
	d := ps.dwToday[key]
	if d == nil {
		d = &dwellSum{}
		ps.dwToday[key] = d
	}
	d.add(x)
}

// nearestStop: the index of the stop nearest along; -1 for none.
func nearestStop(dist []float32, along float64) int {
	best, k := math.Inf(1), -1
	for i, x := range dist {
		if d := math.Abs(float64(x) - along); d < best {
			best, k = d, i
		}
	}
	return k
}

// dwellAt: seconds a bus stands at stop k of trip at now.
func (s *Source) dwellAt(trip int32, k int, now time.Time) float64 {
	cfg := s.Cfg.PositionEstimate
	fixed := cfg.Dwell.Seconds()
	if !cfg.DwellPerStop {
		return fixed
	}
	f := s.st.feed
	ps := s.st.paces
	key := dwellKey{f.Stops[f.TripStops(trip)[k].Stop].ID, dwellBand(now.In(f.Location).Hour())}
	var d dwellSum
	if h, ok := ps.dwHist[key]; ok {
		d.add(h)
	}
	if t := ps.dwToday[key]; t != nil {
		d.add(*t)
	}
	if d.n == 0 {
		return fixed
	}
	own := math.Max(0, (d.near-d.ref*dwellRefRatio)/float64(d.n))
	a := float64(d.n) / float64(d.n+cfg.DwellPriorPassages)
	return a*own + (1-a)*fixed
}

// History on disk: data_dir/state/<source>/dwell/<yyyymmdd>.tsv.gz, one line
// per stop and band: stop, band, seconds near, seconds around, passages.

func (s *Source) dwellDir() string {
	if s.StateDir == "" {
		return ""
	}
	return filepath.Join(s.StateDir, "dwell")
}

func writeDwell(path string, sums map[dwellKey]dwellSum) error {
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
	for k, d := range sums {
		fmt.Fprintf(w, "%s\t%d\t%.1f\t%.1f\t%d\n", k.stop, k.band, d.near, d.ref, d.n)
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

func readDwell(path string, fn func(dwellKey, dwellSum)) error {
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
		if len(x) != 5 {
			continue
		}
		b, e1 := strconv.Atoi(x[1])
		near, e2 := strconv.ParseFloat(x[2], 64)
		ref, e3 := strconv.ParseFloat(x[3], 64)
		n, e4 := strconv.Atoi(x[4])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || b < 0 || b >= len(dwellBands) || n < 0 {
			continue
		}
		fn(dwellKey{x[0], uint8(b)}, dwellSum{near, ref, n})
	}
	return sc.Err()
}

// saveDwell writes today's sums (a copy, in the background unless wait).
func (s *Source) saveDwell(wait bool) {
	ps := s.st.paces
	dir := s.dwellDir()
	if dir == "" || len(ps.dwToday) == 0 {
		return
	}
	sums := make(map[dwellKey]dwellSum, len(ps.dwToday))
	for k, d := range ps.dwToday {
		sums[k] = *d
	}
	path := filepath.Join(dir, strconv.Itoa(ps.day)+".tsv.gz")
	write := func() {
		s.paceIO.Lock()
		defer s.paceIO.Unlock()
		if err := writeDwell(path, sums); err != nil && s.Log != nil {
			s.Log.Warn("saving dwell times failed", "err", err)
		}
	}
	if wait {
		write()
	} else {
		go write()
	}
}

// loadDwellToday picks up today's sums saved before a restart.
func (s *Source) loadDwellToday(day int) {
	dir := s.dwellDir()
	if dir == "" {
		return
	}
	ps := s.st.paces
	readDwell(filepath.Join(dir, strconv.Itoa(day)+".tsv.gz"), func(k dwellKey, d dwellSum) {
		x := ps.dwToday[k]
		if x == nil {
			x = &dwellSum{}
			ps.dwToday[k] = x
		}
		x.add(d)
	})
}

// readDwellHistory sums the history_days days before day and drops older
// files. Called with paceIO held.
func (s *Source) readDwellHistory(day int) map[dwellKey]dwellSum {
	hist := map[dwellKey]dwellSum{}
	dir := s.dwellDir()
	if dir == "" || !s.Cfg.PositionEstimate.DwellPerStop {
		return hist
	}
	d0 := time.Date(day/10000, time.Month(day%10000/100), day%100, 12, 0, 0, 0, time.UTC)
	wanted := map[string]bool{strconv.Itoa(day) + ".tsv.gz": true}
	for i := 1; i <= s.Cfg.PositionEstimate.HistoryDays; i++ {
		name := d0.AddDate(0, 0, -i).Format("20060102") + ".tsv.gz"
		wanted[name] = true
		readDwell(filepath.Join(dir, name), func(k dwellKey, d dwellSum) {
			x := hist[k]
			x.add(d)
			hist[k] = x
		})
	}
	if es, err := os.ReadDir(dir); err == nil {
		for _, e := range es {
			if n := e.Name(); strings.HasSuffix(n, ".tsv.gz") && !wanted[n] {
				os.Remove(filepath.Join(dir, n))
			}
		}
	}
	return hist
}
