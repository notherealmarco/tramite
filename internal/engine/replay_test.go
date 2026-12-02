package engine_test

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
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
	out, err := os.Create(os.Getenv("TRAMITE_REPLAY_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	w := bufio.NewWriter(out)
	defer w.Flush()
	fmt.Fprintln(w, "t\tvehicle\ttrip_id\tstart_date\testimated\tlat\tlon\tgps_lat\tgps_lon\tts")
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
			// What clients see between two versions, every 10 s.
			for last && !next.IsZero() && next.Before(fetched) {
				now = next
				for _, v := range src.Vehicles(engine.VehicleFilter{}) {
					if len(v.ID) == 0 || v.ID[len(v.ID)-1]%5 != 0 {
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
				next = next.Add(10 * time.Second)
			}
			if next.IsZero() {
				next = fetched.Truncate(10 * time.Second).Add(10 * time.Second)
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
