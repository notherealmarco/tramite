package config

import (
	"testing"
	"time"
)

func TestParseDefaultsAndValidation(t *testing.T) {
	c, err := Parse([]byte(`
sources:
  - id: rome
    static: {url: https://example.org/gtfs.zip}
    quirks:
      ghost_memory: {enabled: true, hold: 20m}
`))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Sources[0]
	if c.Listen != ":8080" || s.Quirks.Ghosts.Hold.Duration != 20*time.Minute || s.Quirks.Ghosts.MaxStopsLeft != 2 ||
		s.Quirks.Inference.MaxWait.Duration != 30*time.Minute || s.Realtime.FastPoll.Duration != 2*time.Second ||
		s.Quirks.DayOff.Enabled || s.Quirks.DayOff.MaxDelay.Duration != 3*time.Hour {
		t.Fatalf("defaults: %+v", c)
	}
	for _, bad := range []string{
		`sources: [{id: Rome, static: {url: x}}]`,
		`sources: [{id: a, static: {url: x}}, {id: a, static: {url: y}}]`,
		`sources: [{id: a}]`,
		`sources: [{id: a, static: {url: x, check_every: soon}}]`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

func TestBusOneAndIdleConfig(t *testing.T) {
	c, err := Parse([]byte(`
sources:
  - id: cotral
    static: {url: https://example.org/gtfs.zip}
    realtime: {busone_ws: "wss://proxy.busone.app/cotral/ws", min_poll: 20s, idle_poll: 5m}
`))
	if err != nil {
		t.Fatal(err)
	}
	rt := c.Sources[0].Realtime
	if rt.BusOneWS != "wss://proxy.busone.app/cotral/ws" || rt.IdlePoll.Duration != 5*time.Minute || rt.IdleAfter.Duration != 10*time.Minute {
		t.Fatalf("realtime: %+v", rt)
	}
	c, err = Parse([]byte(`sources: [{id: a, static: {url: x}}]`))
	if err != nil || c.Sources[0].Realtime.IdleAfter.Duration != 0 {
		t.Fatalf("idling must stay off by default: %+v %v", c, err)
	}
	for _, bad := range []string{
		`sources: [{id: a, static: {url: x}, realtime: {busone_ws: "https://proxy.busone.app/a/ws"}}]`,
		`sources: [{id: a, static: {url: x}, realtime: {min_poll: 20s, idle_poll: 10s}}]`,
		`sources: [{id: a, static: {url: x}, realtime: {idle_after: 10m}}]`,
		`sources: [{id: a, static: {url: x}, realtime: {idle_poll: 5m, idle_after: 30s}}]`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

func TestReshapeConfig(t *testing.T) {
	c, err := Parse([]byte(`
sources:
  - id: tper-bo
    static: {url: x}
    agency: b
    stop_ids: {match: "^b(.+)$", replace: "$1"}
    line_variants: {match: "^([0-9]+)[A-Z/]$", replace: "$1"}
`))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Sources[0]
	for in, want := range map[string]string{"b6059": "6059", "f12": ""} {
		got, ok := s.StopIDs.Apply(in)
		if (want == "") == ok || (ok && got != want) {
			t.Errorf("stop %s -> %q %v", in, got, ok)
		}
	}
	for in, want := range map[string]string{"11A": "11", "11/": "11", "13X": "13", "110": "", "11": ""} {
		got, ok := s.LineVariants.Apply(in)
		if (want == "") == ok || (ok && got != want) {
			t.Errorf("line %s -> %q %v", in, got, ok)
		}
	}
	for _, bad := range []string{
		`sources: [{id: a, static: {url: x}, stop_ids: {match: "(", replace: ""}}]`,
		`sources: [{id: a, static: {url: x}, line_variants: {replace: "$1"}}]`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

func TestAreaConfig(t *testing.T) {
	c, err := Parse([]byte(`sources: [{id: sta, static: {url: x}, area: [46.15, 10.3, 47.15, 12.55]}]`))
	if err != nil || len(c.Sources[0].Area) != 4 {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{
		`sources: [{id: a, static: {url: x}, area: [46, 10, 47]}]`,
		`sources: [{id: a, static: {url: x}, area: [47, 10, 46, 12]}]`,
		`sources: [{id: a, static: {url: x}, area: [46, 10, 95, 12]}]`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

func TestPlacesConfig(t *testing.T) {
	c, err := Parse([]byte(`
places:
  provider: google
  bias: {lat: 41.9, lon: 12.5}
  per_ip: {per_minute: 30, per_day: 500}
`))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Places
	if p.APIKeyEnv != "TRAMITE_PLACES_API_KEY" || p.RadiusMeters != 30000 || p.Bias.RadiusMeters != 30000 ||
		p.MonthlyLimit.Autocomplete != 9500 || p.MonthlyLimit.Details != 9500 || p.PerIP.PerDay != 500 {
		t.Fatalf("defaults: %+v", p)
	}
	for _, bad := range []string{
		`places: {provider: mapbox}`,
		`places: {provider: google, radius_m: 60000}`,
		`places: {provider: google, per_ip: {per_day: -1}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

func TestRouteOverrides(t *testing.T) {
	c, err := Parse([]byte(`
sources:
  - id: rome
    static: {url: x}
    routes:
      - {line: MEA, friendly_name: MA, color: "#e27439"}
      - {route: "42", text_color: FFFFFF}
`))
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Sources[0].Routes; len(r) != 2 || r[0].FriendlyName != "MA" || r[0].Color != "E27439" || r[1].TextColor != "FFFFFF" {
		t.Fatalf("routes: %+v", r)
	}
	for _, bad := range []string{
		`sources: [{id: a, static: {url: x}, routes: [{friendly_name: MA}]}]`,
		`sources: [{id: a, static: {url: x}, routes: [{line: MEA, route: "1", friendly_name: MA}]}]`,
		`sources: [{id: a, static: {url: x}, routes: [{line: MEA}]}]`,
		`sources: [{id: a, static: {url: x}, routes: [{line: MEA, color: orange}]}]`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

func TestExampleConfigParses(t *testing.T) {
	c, err := Load("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Sources) == 0 || len(c.Sources[0].Routes) == 0 {
		t.Fatalf("example has no route overrides: %+v", c.Sources)
	}
}

func TestLineScopeConfig(t *testing.T) {
	c, err := Parse([]byte(`sources: [{id: a, static: {url: x}, line_scope: {enabled: true}}, {id: b, static: {url: y}, line_scope: {cover: 0.9}}]`))
	if err != nil {
		t.Fatal(err)
	}
	if ls := c.Sources[0].LineScope; !ls.Enabled || ls.SameAgencyApartMeters != 1500 || ls.SameEndsMeters != 500 || ls.Cover != 0.5 {
		t.Errorf("defaults: %+v", ls)
	}
	if ls := c.Sources[1].LineScope; ls.Enabled || ls.Cover != 0.9 {
		t.Errorf("set: %+v", ls)
	}
	for _, bad := range []string{
		`sources: [{id: a, static: {url: x}, line_scope: {cover: 1.5}}]`,
		`sources: [{id: a, static: {url: x}, line_scope: {same_ends_m: -1}}]`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
