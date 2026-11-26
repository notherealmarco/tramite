package engine

import (
	"testing"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
	"git.marcorealacci.me/marcorealacci/tramite/internal/gtfs"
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
