// Package config reads the service configuration: where to listen, where to
// keep data, and the list of GTFS sources with the processing each one gets.
package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	// Listen address, e.g. ":8080".
	Listen string `yaml:"listen"`
	// DataDir holds the raw feed archive, static GTFS copies and state that
	// must survive a restart.
	DataDir string   `yaml:"data_dir"`
	Sources []Source `yaml:"sources"`
	// Places: place search (autocomplete) through a provider. Off unless a
	// provider and its key are set.
	Places Places `yaml:"places"`
}

// Places configures /v1/places: suggestions while typing and the position of
// the one picked, from a provider (only "google" for now), within its free
// monthly allowance and per-client limits.
type Places struct {
	// Provider: "google" (Places API New), or empty for no place search.
	Provider string `yaml:"provider"`
	// APIKeyEnv names the environment variable holding the provider's key
	// (kept out of the file). Without a key place search is off.
	APIKeyEnv string `yaml:"api_key_env"`
	// Region: country code results are formatted and biased for, e.g. "it".
	Region string `yaml:"region"`
	// Bias: where results are favoured when the client sends no position.
	Bias *Circle `yaml:"bias"`
	// RadiusMeters around the client's position that results are favoured in.
	RadiusMeters float64 `yaml:"radius_m"`
	// MonthlyLimit: billable requests per calendar month (Pacific time, as
	// Google bills) after which place search answers "quota" until next month.
	MonthlyLimit MonthlyLimit `yaml:"monthly_limit"`
	// PerIP limits each client; 0 means no limit.
	PerIP PerIP `yaml:"per_ip"`
	// ClientIPHeader: header carrying the client address when Tramite runs
	// behind a reverse proxy (e.g. X-Forwarded-For, X-Real-IP). Empty: the
	// connection's address.
	ClientIPHeader string `yaml:"client_ip_header"`
}

type Circle struct {
	Lat          float64 `yaml:"lat"`
	Lon          float64 `yaml:"lon"`
	RadiusMeters float64 `yaml:"radius_m"`
}

// MonthlyLimit counts what the provider bills: suggestions typed in a search
// that never picked a result, and positions looked up.
type MonthlyLimit struct {
	Autocomplete int `yaml:"autocomplete"`
	Details      int `yaml:"details"`
}

type PerIP struct {
	PerMinute int `yaml:"per_minute"`
	PerDay    int `yaml:"per_day"`
}

// Source is one GTFS dataset (an operator or a region) with its realtime feeds.
type Source struct {
	// ID prefixes everything from this source in the API, e.g. "rome".
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	// TransitousFeedID is the source's feed id in Transitous/MOTIS (e.g.
	// "it-Lazio-Rome"); ids in responses are then MOTIS-compatible.
	TransitousFeedID string `yaml:"transitous_feed_id"`
	// Timezone overrides the GTFS agency timezone.
	Timezone string `yaml:"timezone"`

	Static   StaticFeed   `yaml:"static"`
	Realtime RealtimeFeed `yaml:"realtime"`
	// Headers sent with every request to this source (API keys, client ids).
	Headers map[string]string `yaml:"headers"`
	// Archive stores every fetched feed under data_dir/raw (for analysis).
	Archive bool `yaml:"archive"`

	Quirks Quirks `yaml:"quirks"`

	// PositionEstimate places buses where they should be now rather than
	// where their last GPS fix was (Rome's are about a minute old).
	PositionEstimate PositionEstimate `yaml:"position_estimate"`

	// Area, when set, is the source's area as [minLat, minLon, maxLat,
	// maxLon] instead of the bounds of its stops: for a feed with a few
	// far stops (STA's long-distance trains reach Calabria and Vienna)
	// that would make it cover places it doesn't serve. Served in
	// /v1/sources (bbox) and used for area queries.
	Area []float64 `yaml:"area"`
	// Agency keeps only this agency's routes (agency_id) and their trips;
	// realtime entities of other agencies' trips are dropped. For a feed
	// that bundles several networks Transitous lists apart (BusOne's TPER:
	// Bologna "b", Ferrara "f"), one source per network.
	Agency string `yaml:"agency"`
	// StopIDs rewrites the feed's stop ids into the API's (and Transitous'):
	// match/replace as Go regexp, e.g. {match: "^b(.+)$", replace: "$1"}.
	// Stops that don't match are dropped: they belong to another source.
	// Applied to the timetable and to realtime stop ids.
	StopIDs *Rewrite `yaml:"stop_ids"`
	// LineVariants: a route whose short name matches is served under the
	// replacement as line name, and its old name becomes its trips'
	// trip_short_name (when empty). BusOne's TPER names variants "11A",
	// "11B", "11/"; TPER and Transitous call them all line "11" with the
	// variant as trip_short_name: {match: "^([0-9]+)[A-Z/]$", replace: "$1"}.
	LineVariants *Rewrite `yaml:"line_variants"`

	// Routes overrides what the feed says about some lines: the name
	// passengers use and the colors. Applied to everything Tramite serves,
	// and listed in /v1/sources so clients apply them to the same lines
	// from other backends (e.g. Transitous journeys).
	Routes []RouteOverride `yaml:"routes"`

	// LineScope: see LineScope.
	LineScope LineScope `yaml:"line_scope"`
}

// LineScope: what one line is when several GTFS routes have the same short
// name. Off, a line is every route with that name in the source (Toscana's
// 5 is Pisa's, Florence's and Livorno's together). On, routes with the same
// name and route_type are one line when:
//   - same agency: their stops come within SameAgencyApartMeters of each
//     other somewhere (two towns' lines stay apart; one line's way out and
//     way back as two routes, on one-way streets, stay together);
//   - any agencies: their main ends (the first and last stop most of their
//     trips have) are the same, either way round, within SameEndsMeters;
//   - different agencies: at least Cover of the shorter route's stops are
//     within 50 m of the other's stops (a line run by several operators).
//
// Chained: A with B and B with C is one line. Checked on 19 Italian feeds
// (Dec 2026): Toscana's and START's lines per town, Trento's and Rovereto's
// apart, Calabria's ways out and back together, GrandaBus's lines shared by
// several operators together.
type LineScope struct {
	Enabled               bool    `yaml:"enabled"`
	SameAgencyApartMeters float64 `yaml:"same_agency_apart_m"`
	SameEndsMeters        float64 `yaml:"same_ends_m"`
	Cover                 float64 `yaml:"cover"`
}

// Rewrite is a regexp substitution on an id or name.
type Rewrite struct {
	Match   string `yaml:"match"`
	Replace string `yaml:"replace"`
	re      *regexp.Regexp
}

// Apply rewrites v; false when v doesn't match.
func (r *Rewrite) Apply(v string) (string, bool) {
	re := r.re
	if re == nil { // built by hand, not by Parse
		re = regexp.MustCompile(r.Match)
	}
	if !re.MatchString(v) {
		return v, false
	}
	return re.ReplaceAllString(v, r.Replace), true
}

func (r *Rewrite) compile() error {
	if r.Match == "" {
		return fmt.Errorf("match is required")
	}
	re, err := regexp.Compile(r.Match)
	if err != nil {
		return err
	}
	r.re = re
	return nil
}

// RouteOverride changes one line (every GTFS route with that short name)
// or one GTFS route. Empty fields keep the feed's value.
type RouteOverride struct {
	// Line: the routes' short name as in the feed, e.g. "MEA".
	Line string `yaml:"line" json:"line,omitempty"`
	// Route: one GTFS route_id instead of a whole line.
	Route string `yaml:"route" json:"routeId,omitempty"`
	// FriendlyName: what passengers call it, e.g. "MA". Shown instead of
	// the short name; the short name stays the line's id.
	FriendlyName string `yaml:"friendly_name" json:"friendlyName,omitempty"`
	// Color and TextColor as in GTFS: hex without "#", e.g. "E27439".
	Color     string `yaml:"color" json:"color,omitempty"`
	TextColor string `yaml:"text_color" json:"textColor,omitempty"`
}

type StaticFeed struct {
	URL string `yaml:"url"`
	// How often to check for a new timetable (conditional request).
	CheckEvery Duration `yaml:"check_every"`
}

type RealtimeFeed struct {
	TripUpdates      string `yaml:"trip_updates"`
	VehiclePositions string `yaml:"vehicle_positions"`
	Alerts           string `yaml:"alerts"`
	// MinPoll is the shortest time between two requests when the upstream
	// can't answer "not modified" (every check downloads the whole feed).
	MinPoll Duration `yaml:"min_poll"`
	// FastPoll is the check interval around an expected update when the
	// upstream supports conditional requests.
	FastPoll Duration `yaml:"fast_poll"`
	// MaxAge: a feed whose own timestamp is older than this is stale and
	// ignored (buses not shown, departures back on the timetable).
	MaxAge Duration `yaml:"max_age"`
	// BusOneWS: BusOne's WebSocket for this feed (wss://proxy.busone.app/<ns>/ws).
	// When set, a feed is downloaded when BusOne announces a new version
	// (still at most once every MinPoll) instead of every MinPoll; if the
	// socket is down, polling takes over.
	BusOneWS string `yaml:"busone_ws"`
	// IdlePoll: when set, a source nobody has asked about for IdleAfter is
	// checked only this often; the next request wakes it (immediate fetch).
	IdlePoll Duration `yaml:"idle_poll"`
	// IdleAfter: time without requests after which the source idles
	// (default 10m; only with IdlePoll).
	IdleAfter Duration `yaml:"idle_after"`
}

// Quirks switches on processing a source needs. Everything is off by default:
// a source without quirks is served as it comes.
type Quirks struct {
	Ghosts    GhostQuirk     `yaml:"ghost_memory"`
	Inference InferenceQuirk `yaml:"inference"`
	DayOff    DayOffQuirk    `yaml:"day_off_times"`
	// CurrentStop: see CurrentStopQuirk.
	CurrentStop CurrentStopQuirk `yaml:"current_stop_from_predictions"`
	// MissingBus: see MissingBusQuirk.
	MissingBus MissingBusQuirk `yaml:"missing_bus"`
	// LateBuses: see LateBusesQuirk.
	LateBuses LateBusesQuirk `yaml:"late_buses"`
}

// LateBusesQuirk: a stop's board looks at the trips due there from 90
// minutes ago on, by the timetable. A bus running later than that (Rome,
// 2 Dec 2026: 60s 69 and 95 minutes late) was left off the board although
// its live time is known. With this on, trips due there up to Lookback ago
// are looked at too, but only those with a bus or a forecast on them.
type LateBusesQuirk struct {
	Enabled  bool     `yaml:"enabled"`
	Lookback Duration `yaml:"lookback"`
}

// MissingBusQuirk: a timetable-only departure whose trip should have left
// its first stop more than After ago, with no bus and no forecast on it, is
// marked NO_BUS instead of NO_RT_DATA. A bus going by now would be on the
// feeds already, so such a time is either a run that won't come or a bus
// that runs it under another trip (Rome, Nov 2026: its own bus passed near
// its time 2-2.5% of the time). Clients may hide it next to a live bus of
// the same line. Only while both feeds are fresh.
type MissingBusQuirk struct {
	Enabled bool     `yaml:"enabled"`
	After   Duration `yaml:"after"`
}

// CurrentStopQuirk: the positions feed lags the trip updates (Rome: about
// 50 s), so for a while after a bus passes a stop it still says the bus is
// heading there. A bus's current stop is then the later of its position's
// stop and the first stop its trip update still predicts (skipped stops
// aside). The position itself, and what Tramite works out from it (the
// position estimate, ghost memory), keep the position's stop.
type CurrentStopQuirk struct {
	Enabled bool `yaml:"enabled"`
}

// PositionEstimate: each bus's last GPS fix, taken at its own timestamp, is
// moved along the trip's shape for the time since, stop to stop, at the
// pace buses really keep between those two stops: the last ones through
// there, else the usual pace at that hour on previous days, else the bus's
// own recent speed. Off: buses are where the feed says, as before.
type PositionEstimate struct {
	Enabled bool `yaml:"enabled"`
	// PushEvery: how often streams get the moved positions (they also get
	// them whenever a feed changes).
	PushEvery Duration `yaml:"push_every"`
	// OffRouteMeters: a fix farther than this from the trip's shape (a
	// detour, a wrong trip) is shown as it is.
	OffRouteMeters float64 `yaml:"off_route_m"`
	// TerminusMeters: a bus whose fix is within this distance of its first
	// stop is waiting there: not moved until a fix shows it has left.
	TerminusMeters float64 `yaml:"terminus_m"`
	// RecentWindow and RecentBuses: the pace of the last RecentBuses buses
	// between two stops within RecentWindow (median).
	RecentWindow Duration `yaml:"recent_window"`
	RecentBuses  int      `yaml:"recent_buses"`
	// HistoryDays of stop-to-stop times kept for the usual pace per hour
	// (under data_dir/state).
	HistoryDays int `yaml:"history_days"`
	// MaxAge: a fix older than this is shown as it is.
	MaxAge Duration `yaml:"max_age"`
	// Dwell: time a bus stands at each stop on the way (0: none, it moves
	// at an even pace from stop to stop). The stop-to-stop time stays the
	// same: the bus drives faster between stops and stands at them.
	Dwell Duration `yaml:"dwell"`
	// StopRadiusMeters: with Dwell, a fix this close to a stop is a bus
	// standing there: it stays for half a dwell before going on.
	StopRadiusMeters float64 `yaml:"stop_radius_m"`
	// DwellPerStop: how long buses stand at each stop, by time of day, is
	// learned from the fixes (history_days kept); Dwell is the value for a
	// stop not known yet. A stop with n passages gets n / (n +
	// DwellPriorPassages) of its own value, the rest from Dwell.
	DwellPerStop       bool `yaml:"dwell_per_stop"`
	DwellPriorPassages int  `yaml:"dwell_prior_passages"`
	// MaxFixGap: two fixes of a bus further apart than this time nothing
	// (stop passages, dwell): the bus could have done anything between.
	MaxFixGap Duration `yaml:"max_fix_gap"`
}

// DayOffQuirk: predicted times with the right time of day on the wrong day
// (Rome, on trips running after midnight: a day late or a day early). A
// prediction more than 12 hours from the timetable is moved by whole days
// to the day nearest the timetable.
type DayOffQuirk struct {
	Enabled bool `yaml:"enabled"`
	// A moved prediction still further than this from the timetable is not
	// a day-off error: it is dropped (the stop then has no prediction).
	MaxDelay Duration `yaml:"max_delay"`
}

// GhostQuirk: buses that vanish from the feeds near the end of their trip
// and reappear when the driver sets the next trip.
type GhostQuirk struct {
	Enabled bool `yaml:"enabled"`
	// A bus counts as a ghost if it vanished with at most this many stops
	// left on its trip.
	MaxStopsLeft int `yaml:"max_stops_left"`
	// How long a vanished bus is remembered.
	Hold Duration `yaml:"hold"`
}

// InferenceQuirk: timetable-only departures from a terminus that a known bus
// (coming back from the other direction, or remembered there) should run.
type InferenceQuirk struct {
	Enabled bool `yaml:"enabled"`
	// Least time at the terminus between arriving and leaving again.
	Turnaround Duration `yaml:"turnaround"`
	// A bus whose trip ends within this distance of the terminus counts.
	MaxEndDistanceMeters float64 `yaml:"max_end_distance_m"`
	// A bus that could only leave this much after the timetable is more
	// likely to run a later departure.
	MaxDelay Duration `yaml:"max_delay"`
	// Only departures within this time of their terminus start are looked at.
	Horizon Duration `yaml:"horizon"`
	// Inferred times further away than this at a stop are shown as scheduled.
	MaxWait Duration `yaml:"max_wait"`
	// Keep only one inferred departure per line and terminus: the first on
	// time one, else the first delayed one.
	FirstOnly bool `yaml:"first_only"`
	// Infer nothing for a line and terminus while one of its departures is
	// live and has not left yet: that bus goes first, or is the one we would
	// infer, with the operator's time.
	NoneIfWaiting bool `yaml:"none_if_waiting"`
}

// Duration reads "90s", "15m" etc.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

var (
	idRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	colorRe = regexp.MustCompile(`^[0-9A-Fa-f]{6}$`)
)

// Load reads and validates a config file, filling in defaults.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Config, error) {
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	c.applyDefaults()
	return &c, c.validate()
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	p := &c.Places
	if p.APIKeyEnv == "" {
		p.APIKeyEnv = "TRAMITE_PLACES_API_KEY"
	}
	if p.RadiusMeters == 0 {
		p.RadiusMeters = 30000
	}
	if p.Bias != nil && p.Bias.RadiusMeters == 0 {
		p.Bias.RadiusMeters = p.RadiusMeters
	}
	// Google's free allowance is 10,000 of each a month: stop a bit before.
	if p.MonthlyLimit.Autocomplete == 0 {
		p.MonthlyLimit.Autocomplete = 9500
	}
	if p.MonthlyLimit.Details == 0 {
		p.MonthlyLimit.Details = 9500
	}
	for i := range c.Sources {
		s := &c.Sources[i]
		def := func(d *Duration, v time.Duration) {
			if d.Duration == 0 {
				d.Duration = v
			}
		}
		def(&s.Static.CheckEvery, 6*time.Hour)
		def(&s.Realtime.MinPoll, 15*time.Second)
		def(&s.Realtime.FastPoll, 2*time.Second)
		def(&s.Realtime.MaxAge, 10*time.Minute)
		if s.Realtime.IdlePoll.Duration > 0 {
			def(&s.Realtime.IdleAfter, 10*time.Minute)
		}
		def(&s.Quirks.Ghosts.Hold, 15*time.Minute)
		for j := range s.Routes {
			r := &s.Routes[j]
			r.Color = strings.ToUpper(strings.TrimPrefix(r.Color, "#"))
			r.TextColor = strings.ToUpper(strings.TrimPrefix(r.TextColor, "#"))
		}
		if s.Quirks.Ghosts.MaxStopsLeft == 0 {
			s.Quirks.Ghosts.MaxStopsLeft = 2
		}
		def(&s.Quirks.DayOff.MaxDelay, 3*time.Hour)
		pe := &s.PositionEstimate
		def(&pe.PushEvery, 5*time.Second)
		def(&pe.RecentWindow, 20*time.Minute)
		def(&pe.MaxAge, 5*time.Minute)
		def(&pe.MaxFixGap, 75*time.Second)
		if pe.DwellPriorPassages == 0 {
			pe.DwellPriorPassages = 20
		}
		if pe.OffRouteMeters == 0 {
			pe.OffRouteMeters = 60
		}
		if pe.TerminusMeters == 0 {
			pe.TerminusMeters = 50
		}
		if pe.RecentBuses == 0 {
			pe.RecentBuses = 3
		}
		if pe.HistoryDays == 0 {
			pe.HistoryDays = 7
		}
		ls := &s.LineScope
		if ls.SameAgencyApartMeters == 0 {
			ls.SameAgencyApartMeters = 1500
		}
		if ls.SameEndsMeters == 0 {
			ls.SameEndsMeters = 500
		}
		if ls.Cover == 0 {
			ls.Cover = 0.5
		}
		q := &s.Quirks.Inference
		def(&q.Turnaround, 3*time.Minute)
		def(&q.MaxDelay, time.Hour)
		def(&q.Horizon, time.Hour)
		def(&q.MaxWait, 30*time.Minute)
		if q.MaxEndDistanceMeters == 0 {
			q.MaxEndDistanceMeters = 300
		}
	}
}

func (c *Config) validate() error {
	switch p := c.Places; {
	case p.Provider != "" && p.Provider != "google":
		return fmt.Errorf("places.provider %q: only \"google\" is supported", p.Provider)
	case p.RadiusMeters < 0 || p.RadiusMeters > 50000 || (p.Bias != nil && (p.Bias.RadiusMeters < 0 || p.Bias.RadiusMeters > 50000)):
		return fmt.Errorf("places: radius_m must be at most 50000")
	case p.MonthlyLimit.Autocomplete < 0 || p.MonthlyLimit.Details < 0 || p.PerIP.PerMinute < 0 || p.PerIP.PerDay < 0:
		return fmt.Errorf("places: limits must not be negative")
	}
	seen := map[string]bool{}
	for i := range c.Sources {
		s := &c.Sources[i]
		if a := s.Area; a != nil && (len(a) != 4 || a[0] > a[2] || a[1] > a[3] || a[0] < -90 || a[2] > 90 || a[1] < -180 || a[3] > 180) {
			return fmt.Errorf("source %s: area must be [minLat, minLon, maxLat, maxLon]", s.ID)
		}
		for name, rw := range map[string]*Rewrite{"stop_ids": s.StopIDs, "line_variants": s.LineVariants} {
			if rw == nil {
				continue
			}
			if err := rw.compile(); err != nil {
				return fmt.Errorf("source %s: %s: %w", s.ID, name, err)
			}
		}
		if !idRe.MatchString(s.ID) {
			return fmt.Errorf("source id %q: use lowercase letters, digits and dashes", s.ID)
		}
		if seen[s.ID] {
			return fmt.Errorf("source id %q used twice", s.ID)
		}
		seen[s.ID] = true
		if s.Static.URL == "" {
			return fmt.Errorf("source %s: static.url is required", s.ID)
		}
		rt := s.Realtime
		switch {
		case rt.BusOneWS != "" && !strings.HasPrefix(rt.BusOneWS, "ws://") && !strings.HasPrefix(rt.BusOneWS, "wss://"):
			return fmt.Errorf("source %s: realtime.busone_ws must start with wss:// (or ws://)", s.ID)
		case rt.IdlePoll.Duration < 0 || rt.IdleAfter.Duration < 0:
			return fmt.Errorf("source %s: realtime.idle_poll and idle_after must not be negative", s.ID)
		case rt.IdlePoll.Duration > 0 && rt.IdlePoll.Duration < rt.MinPoll.Duration:
			return fmt.Errorf("source %s: realtime.idle_poll (%s) is shorter than min_poll (%s)", s.ID, rt.IdlePoll, rt.MinPoll)
		case rt.IdlePoll.Duration > 0 && rt.IdleAfter.Duration < time.Minute:
			// Open streams renew their sources every ~20 s.
			return fmt.Errorf("source %s: realtime.idle_after must be at least 1m", s.ID)
		case rt.IdleAfter.Duration > 0 && rt.IdlePoll.Duration == 0:
			return fmt.Errorf("source %s: realtime.idle_after needs idle_poll", s.ID)
		}
		if pe := s.PositionEstimate; pe.PushEvery.Duration < time.Second || pe.OffRouteMeters < 0 || pe.TerminusMeters < 0 ||
			pe.RecentBuses < 0 || pe.HistoryDays < 0 || pe.RecentWindow.Duration < 0 || pe.MaxAge.Duration < 0 ||
			pe.Dwell.Duration < 0 || pe.StopRadiusMeters < 0 || pe.DwellPriorPassages < 0 || pe.MaxFixGap.Duration < 0 {
			return fmt.Errorf("source %s: position_estimate: push_every must be at least 1s, the rest not negative", s.ID)
		}
		if ls := s.LineScope; ls.SameAgencyApartMeters < 0 || ls.SameEndsMeters < 0 || ls.Cover < 0 || ls.Cover > 1 {
			return fmt.Errorf("source %s: line_scope: distances must not be negative, cover is 0..1", s.ID)
		}
		for _, r := range s.Routes {
			switch {
			case (r.Line == "") == (r.Route == ""):
				return fmt.Errorf("source %s: each of routes needs line or route, not both", s.ID)
			case r.FriendlyName == "" && r.Color == "" && r.TextColor == "":
				return fmt.Errorf("source %s: route override %s%s changes nothing", s.ID, r.Line, r.Route)
			case (r.Color != "" && !colorRe.MatchString(r.Color)) || (r.TextColor != "" && !colorRe.MatchString(r.TextColor)):
				return fmt.Errorf("source %s: route override %s%s: colors are 6 hex digits, e.g. E27439", s.ID, r.Line, r.Route)
			}
		}
	}
	return nil
}
