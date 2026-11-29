package engine

import (
	"testing"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfstest"
)

func TestApplyRouteOverrides(t *testing.T) {
	f := &gtfs.Feed{
		Routes:   []gtfs.Route{{ID: "MEA", ShortName: "MEA", Color: "E27439"}, {ID: "MEB", ShortName: "MEB"}, {ID: "MEB1", ShortName: "MEB1"}},
		RouteIdx: map[string]int32{"MEA": 0, "MEB": 1, "MEB1": 2},
	}
	applyRouteOverrides(f, []config.RouteOverride{
		{Route: "MEB1", Color: "111111"},
		{Line: "mea", FriendlyName: "MA"},
		{Line: "MEB1", FriendlyName: "MB1", Color: "0570B5"},
	})
	a, b, b1 := f.Routes[0], f.Routes[1], f.Routes[2]
	if a.FriendlyName != "MA" || a.Color != "E27439" {
		t.Errorf("line override (case-insensitive, keeps the feed's color): %+v", a)
	}
	if b.FriendlyName != "" || b.Color != "" {
		t.Errorf("untouched: %+v", b)
	}
	if b1.FriendlyName != "MB1" || b1.Color != "111111" {
		t.Errorf("route override wins over line override: %+v", b1)
	}
}

func TestCovers(t *testing.T) {
	s := NewSource(config.Source{ID: "rome"}, "")
	box := BBox{41.85, 12.45, 41.95, 12.55}
	if s.Covers(box) {
		t.Fatal("covers an area before any timetable")
	}
	f, err := gtfs.Load(gtfstest.Zip(gtfstest.Line60), nil, "v1")
	if err != nil {
		t.Fatal(err)
	}
	s.SetStatic(f)
	if b := s.Status().BBox; len(b) != 4 || b[0] != 41.90 || b[1] != 12.50 || b[2] != 41.92 || b[3] != 12.52 {
		t.Errorf("status bbox %v", b)
	}
	// Stops span 41.90–41.92, 12.50–12.52.
	for _, c := range []struct {
		box  BBox
		want bool
	}{
		{box, true},
		{BBox{41.91, 12.51, 41.911, 12.511}, true}, // inside, between stops
		{BBox{45.0, 7.6, 45.1, 7.7}, false},        // Turin
		{BBox{41.93, 12.50, 41.95, 12.52}, false},  // just north
	} {
		if got := s.Covers(c.box); got != c.want {
			t.Errorf("Covers(%v) = %v, want %v", c.box, got, c.want)
		}
	}
}

func TestAreaOverride(t *testing.T) {
	s := NewSource(config.Source{ID: "rome", Area: []float64{41.91, 12.51, 41.92, 12.52}}, "")
	f, err := gtfs.Load(gtfstest.Zip(gtfstest.Line60), nil, "v1")
	if err != nil {
		t.Fatal(err)
	}
	s.SetStatic(f)
	if b := s.Status().BBox; len(b) != 4 || b[0] != 41.91 || b[3] != 12.52 {
		t.Fatalf("bbox %v, want the configured area", b)
	}
	// Stop A (41.90, 12.50) is outside the configured area.
	if s.Covers(BBox{41.895, 12.495, 41.905, 12.505}) {
		t.Error("covers stop A's spot outside the configured area")
	}
	if !s.Covers(BBox{41.915, 12.515, 41.916, 12.516}) {
		t.Error("doesn't cover inside the area")
	}
}
