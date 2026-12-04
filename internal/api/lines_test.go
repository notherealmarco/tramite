package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"git.marcorealacci.me/marcorealacci/tramite/internal/api"
	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/engine"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	g "git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
	"git.marcorealacci.me/marcorealacci/tramite/internal/service"
)

// Pisa's 5 (with a shape) and Florence's 5, 60 km apart, lines scoped.
func linesServer(t *testing.T) (*httptest.Server, g.Net) {
	t.Helper()
	net := g.Net{Lat: 43.70, Lon: 10.40, Shapes: map[string][][2]float64{"SP": {{0, 0}, {1200, 0}}}}
	for i, id := range []string{"p1", "p2", "p3"} {
		net.Stops = append(net.Stops, g.NetStop{ID: id, East: 600 * float64(i)},
			g.NetStop{ID: "f" + id[1:], East: 60000 + 600*float64(i), North: 5000})
	}
	net.Routes = []g.NetRoute{
		{ID: "P5", Agency: "UPI", Name: "5", Type: 3, Trips: []g.NetTrip{
			{ID: "p-out", Stops: []string{"p1", "p2", "p3"}, Start: "14:20:00", Dir: 0, Shape: "SP"},
			{ID: "p-in", Stops: []string{"p3", "p2", "p1"}, Start: "14:50:00", Dir: 1}}},
		{ID: "F5", Agency: "UFI", Name: "5", Type: 3, Trips: []g.NetTrip{
			{ID: "f-out", Stops: []string{"f1", "f2", "f3"}, Start: "14:20:00", Dir: 0}}},
	}
	cfg, err := config.Parse([]byte(`sources: [{id: tos, transitous_feed_id: it-Toscana-AT, static: {url: x}, line_scope: {enabled: true}}]`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	svc := service.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	src := svc.Source("tos")
	now := g.At(14, 30, 0)
	src.Now = func() time.Time { return now }
	f, err := gtfs.LoadWith(net.Zip(), nil, "v1", src.LoadOptions())
	if err != nil {
		t.Fatal(err)
	}
	src.SetStatic(f)
	srv := httptest.NewServer((&api.API{Svc: svc}).Handler())
	t.Cleanup(srv.Close)
	return srv, net
}

func getLine(t *testing.T, u string, v any) int {
	t.Helper()
	r, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode == 200 && v != nil {
		if err := json.NewDecoder(r.Body).Decode(v); err != nil {
			t.Fatal(err)
		}
	}
	return r.StatusCode
}

func TestLinesEndpoints(t *testing.T) {
	srv, net := linesServer(t)
	lat, lon := net.Point(600, 0)
	near := url.Values{"number": {"5"}, "near": {fmtPoint(lat, lon)}}
	var lines []engine.LineInfo
	if code := getLine(t, srv.URL+"/v1/lines?"+near.Encode(), &lines); code != 200 {
		t.Fatalf("status %d", code)
	}
	if len(lines) != 1 || lines[0].LineID != "it-Toscana-AT_5@P5" || lines[0].Distance == nil || len(lines[0].Destinations) != 2 ||
		lines[0].Destinations[0].Stops != nil {
		t.Fatalf("lines near Pisa: %+v", lines)
	}
	near.Set("within", "50000")
	near.Set("near", fmtPoint(net.Point(30000, 0)))
	if getLine(t, srv.URL+"/v1/lines?"+near.Encode(), &lines); len(lines) != 2 || lines[0].LineID != "it-Toscana-AT_5@P5" {
		t.Fatalf("both, Pisa's nearer: %+v", lines)
	}

	var l engine.LineInfo
	if code := getLine(t, srv.URL+"/v1/lines/"+url.PathEscape("it-Toscana-AT_5@P5"), &l); code != 200 {
		t.Fatalf("line: status %d", code)
	}
	d := l.Destinations
	if len(d) != 2 || len(d[0].Stops) != 3 || (d[0].ShapeID != "it-Toscana-AT_SP" && d[1].ShapeID != "it-Toscana-AT_SP") {
		t.Fatalf("line: %+v", l)
	}
	var sh struct {
		ShapeID, Points string
		Precision       int
	}
	if code := getLine(t, srv.URL+"/v1/shapes/it-Toscana-AT_SP", &sh); code != 200 || sh.Points == "" || sh.Precision != 6 {
		t.Fatalf("shape: %d %+v", code, sh)
	}

	for path, want := range map[string]int{
		"/v1/lines/it-Toscana-AT_5%40F5":                 200,
		"/v1/lines/it-Toscana-AT_5":                      404, // two lines: ask by their ids
		"/v1/lines/it-Toscana-AT_5%40NOPE":               404,
		"/v1/lines/nope_5":                               404,
		"/v1/lines/it-Toscana-AT_5/vehicles":             200, // a number still names every 5
		"/v1/lines/it-Toscana-AT_5%40P5/vehicles":        200,
		"/v1/shapes/it-Toscana-AT_NOPE":                  404,
		"/v1/lines?near=43.7,10.4":                       400,
		"/v1/lines?number=5":                             400,
		"/v1/lines?number=5&near=x":                      400,
		"/v1/lines?number=5&near=43.7,10.4&within=0":     400,
		"/v1/lines?number=5&near=43.7,10.4&within=90000": 400,
		"/v1/lines?number=5&near=10,10":                  200,
	} {
		if code := getLine(t, srv.URL+path, nil); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
}

func fmtPoint(lat, lon float64) string {
	b, _ := json.Marshal([]float64{lat, lon})
	return string(b[1 : len(b)-1])
}
