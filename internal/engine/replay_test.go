package engine_test

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	"git.marcorealacci.me/marcorealacci/tramite/internal/live"
)

// TestReplay replays archived vehicle feeds through the position estimate
// and writes what a client would have been shown every 10 s, to compare
// with where the buses really were (analysis outside this repo). Skipped
// unless TRAMITE_REPLAY is set:
//
//	TRAMITE_REPLAY=<raw/rome/vehicle_positions> TRAMITE_REPLAY_STATIC=<zip>
//	TRAMITE_REPLAY_DAYS=2026-11-26,2026-11-27,2026-11-28 (the last is written)
//	TRAMITE_REPLAY_OUT=<file.tsv>
//	TRAMITE_REPLAY_ESTIMATE='{enabled: true, dwell: 10s}' (optional)
//	TRAMITE_REPLAY_EVERY=3s (optional, default 10s: how often clients look)
//	TRAMITE_REPLAY_RIDERS=<riders.tsv.gz> (optional: instead of a fifth of the
//	  buses, those within 1.2 km of each simulated passenger; see the app's
//	  test/board_sim_test.dart)
//	TRAMITE_REPLAY_OUT ending in .gz is gzipped
func TestReplay(t *testing.T) {
	raw := os.Getenv("TRAMITE_REPLAY")
	if raw == "" {
		t.Skip("TRAMITE_REPLAY not set")
	}
	days := strings.Split(os.Getenv("TRAMITE_REPLAY_DAYS"), ",")
	// TRAMITE_REPLAY_ESTIMATE: the position_estimate options (YAML flow map).
	pe := os.Getenv("TRAMITE_REPLAY_ESTIMATE")
	if pe == "" {
		pe = "{enabled: true}"
	}
	cfg, err := config.Parse([]byte(`sources: [{id: rome, static: {url: x}, position_estimate: ` + pe + `}]`))
	if err != nil {
		t.Fatal(err)
	}
	var now time.Time
	src := engine.NewSource(cfg.Sources[0], t.TempDir())
	src.Now = func() time.Time { return now }
	zb, err := os.ReadFile(os.Getenv("TRAMITE_REPLAY_STATIC"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := gtfs.LoadWith(zb, nil, "v", src.LoadOptions())
	if err != nil {
		t.Fatal(err)
	}
	src.SetStatic(f)
	every := 10 * time.Second
	if e := os.Getenv("TRAMITE_REPLAY_EVERY"); e != "" {
		if every, err = time.ParseDuration(e); err != nil {
			t.Fatal(err)
		}
	}
	var riders map[int]*rider
	if p := os.Getenv("TRAMITE_REPLAY_RIDERS"); p != "" {
		if riders, err = readRiders(p); err != nil {
			t.Fatal(err)
		}
	}
	outPath := os.Getenv("TRAMITE_REPLAY_OUT")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	var sink io.Writer = out
	if strings.HasSuffix(outPath, ".gz") {
		zw := gzip.NewWriter(out)
		defer zw.Close()
		sink = zw
	}
	w := bufio.NewWriter(sink)
	defer w.Flush()
	if riders != nil {
		fmt.Fprintln(w, "ride\tt\tvehicle\ttrip_id\tstart_date\tline\testimated\tlat\tlon\tgps_lat\tgps_lon\tts")
	} else {
		fmt.Fprintln(w, "t\tvehicle\ttrip_id\tstart_date\testimated\tlat\tlon\tgps_lat\tgps_lon\tts")
	}
	for di, day := range days {
		files, _ := filepath.Glob(filepath.Join(raw, day, "*.pb.gz"))
		sort.Strings(files)
		last := di == len(days)-1
		var next time.Time // the next 10 s mark, from the day's first version
		for _, p := range files {
			fetched, err := time.ParseInLocation("2006-01-02150405", day+filepath.Base(p)[:6], time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			// What clients see between two versions, every `every`: a fifth
			// of the buses, or (riders) those around each passenger.
			for last && !next.IsZero() && next.Before(fetched) {
				now = next
				vs := src.Vehicles(engine.VehicleFilter{})
				if riders != nil {
					writeNearRiders(w, riders, now, vs)
				}
				for _, v := range vs {
					if riders != nil || len(v.ID) == 0 || v.ID[len(v.ID)-1]%5 != 0 {
						continue // a fifth of the buses is enough
					}
					glat, glon := v.Lat, v.Lon
					if v.Estimated {
						glat, glon = v.GPSLat, v.GPSLon
					}
					e := 0
					if v.Estimated {
						e = 1
					}
					fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%.6f\t%.6f\t%.6f\t%.6f\t%d\n", now.Unix(), v.ID, v.GTFSTripID, v.StartDate,
						e, v.Lat, v.Lon, glat, glon, v.Timestamp.Unix())
				}
				next = next.Add(every)
			}
			if next.IsZero() {
				next = fetched.Truncate(every).Add(every)
			}
			now = fetched
			b, err := readGz(p)
			if err != nil {
				t.Fatal(err)
			}
			ts, vs, err := live.ParseVehicles(b)
			if err != nil {
				t.Fatal(err)
			}
			src.ApplyVehicles(ts, vs)
		}
		t.Logf("replayed %s: %d versions", day, len(files))
	}
}

func readGz(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}

// A simulated passenger (TRAMITE_REPLAY_RIDERS, from the app's on-board
// detector simulator): where they are each second from t0.
type rider struct {
	t0       int64
	lat, lon []float64
}

// readRiders reads "ride\tt\tlat\tlon" lines (gzipped), one per second.
func readRiders(p string) (map[int]*rider, error) {
	b, err := readGz(p)
	if err != nil {
		return nil, err
	}
	rs := map[int]*rider{}
	for i, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if i == 0 {
			continue // header
		}
		var id int
		var ts int64
		var lat, lon float64
		if _, err := fmt.Sscanf(strings.ReplaceAll(line, "\t", " "), "%d %d %f %f", &id, &ts, &lat, &lon); err != nil {
			return nil, fmt.Errorf("riders line %d: %w", i+1, err)
		}
		r := rs[id]
		if r == nil {
			r = &rider{t0: ts}
			rs[id] = r
		}
		r.lat = append(r.lat, lat)
		r.lon = append(r.lon, lon)
	}
	return rs, nil
}

// nearMeters: what the app follows around you (NearBuses, 1.2 km each way).
const nearMeters = 1200

// writeNearRiders writes, for each passenger about at [now], the buses within
// nearMeters of them (a square, as the app's area topic).
func writeNearRiders(w io.Writer, rs map[int]*rider, now time.Time, vs []engine.VehicleInfo) {
	at := now.Unix()
	for id, r := range rs {
		i := at - r.t0
		if i < 0 || i >= int64(len(r.lat)) {
			continue
		}
		lat, lon := r.lat[i], r.lon[i]
		dLat := nearMeters / 111320.0
		dLon := nearMeters / (111320 * math.Cos(lat*math.Pi/180))
		for _, v := range vs {
			if math.Abs(v.Lat-lat) > dLat || math.Abs(v.Lon-lon) > dLon {
				continue
			}
			glat, glon, e := v.Lat, v.Lon, 0
			if v.Estimated {
				glat, glon, e = v.GPSLat, v.GPSLon, 1
			}
			fmt.Fprintf(w, "%d\t%d\t%s\t%s\t%s\t%s\t%d\t%.6f\t%.6f\t%.6f\t%.6f\t%d\n", id, at, v.ID, v.GTFSTripID, v.StartDate,
				v.RouteShortName, e, v.Lat, v.Lon, glat, glon, v.Timestamp.Unix())
		}
	}
}
