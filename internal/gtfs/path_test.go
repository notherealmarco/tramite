package gtfs_test

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
)

// Shapes whose points come out of order and in several runs, and one that
// is a straight line with 200 points: paths are whole and simplified.
func TestPaths(t *testing.T) {
	files := map[string]string{}
	for k, v := range gtfstest.Line60 {
		files[k] = v
	}
	var b strings.Builder
	b.WriteString("shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n")
	// L: an L, sequence 3 first, then 1, then (after S) 2.
	b.WriteString("L,41.9100,12.5100,3\nL,41.9000,12.5000,1\n")
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&b, "S,%.6f,12.5000,%d\n", 41.9+float64(i)*0.0001, i)
	}
	b.WriteString("L,41.9000,12.5100,2\n")
	files["shapes.txt"] = b.String()
	for _, shapes := range []bool{false, true} {
		f, err := gtfs.LoadWith(gtfstest.Zip(files), nil, "v1", gtfs.Options{Paths: true, Shapes: shapes})
		if err != nil {
			t.Fatal(err)
		}
		l, s := f.Paths["L"], f.Paths["S"]
		if l.Len() != 3 || s.Len() != 2 {
			t.Fatalf("shapes %v: L %v, S %d points", shapes, l, s.Len())
		}
		if lat, lon := l.At(1); math.Abs(lat-41.9) > 1e-5 || math.Abs(lon-12.51) > 1e-5 {
			t.Errorf("shapes %v: L's corner %v,%v", shapes, lat, lon)
		}
	}
	// Google's own example of its polyline format (precision 5; the
	// algorithm is the same at any precision).
	p := gtfs.Path{3850000, -12020000, 4070000, -12095000, 4325200, -12645300}
	if got := p.Encode(); got != "_p~iF~ps|U_ulLnnqC_mqNvxq`@" {
		t.Errorf("encoded %q", got)
	}
}
