# Tramite

The real-time API server for [Trames](https://github.com/notherealmarco/trames)

Realtime transit data, prepared from GTFS feeds for the app. Tramite fetches the
static timetable and the GTFS-Realtime feeds of each configured source, keeps
them in memory, fixes what it knows how to fix, and serves small,
ready-to-display answers (JSON, pushed over SSE), so clients never download a
whole city's feed.

Many quirks have been added to workaround issues in the official feed of my city (Rome). 

## What it does

- **Fetching.** Static GTFS: checked every few hours with conditional
  requests. Realtime: adaptive polling. Tramite learns each feed's update
  rhythm, waits after a new version and checks every couple of seconds
  around the expected next one. This works when the upstream answers
  `304 Not Modified`; otherwise it polls at a fixed, polite interval.
- **BusOne announcements** (`busone_ws`, optional): BusOne's WebSocket says
  when a feed has a new version; Tramite downloads it then, still at most
  once every `min_poll`, and not at all while nothing changes. With the
  socket down it falls back to polling.
- **Idling** (`idle_poll`, optional): a source nobody asked about for
  `idle_after` (default 10 min) is checked only every `idle_poll`. A request
  about it (a stop, trip, line, its trip-updates feed, an area its stops
  touch, or an open stream following any of these) wakes it with an
  immediate fetch; that first answer can be up to `idle_poll` old.
  An idling feed is not flagged stale. `tramite_source_idle`,
  `tramite_busone_socket_up` and `tramite_fetch_triggers_total` show what
  happens.
- **Stale feeds.** A feed whose own timestamp is older than `max_age`
  (default 10 min) is flagged stale and its data ignored: no live buses,
  departures back on the timetable, polling slowed to `min_poll`. It's also
  flagged when it stops changing for much longer than its usual interval.
- **Matching.** Realtime trips are matched to the timetable by trip id, else
  by run (line, direction, start time) when the ids come from another
  timetable version.
- **Quirks**, switched on per source:
  - `day_off_times`: a prediction more than 12 hours from the timetable has
    the right time on the wrong day:
    it is moved by whole days to the day nearest the timetable, or dropped
    if it is then still more than `max_delay` (default 3 h) away. Counted in
    `tramite_day_off_times_total`.
  - `current_stop_from_predictions`: a bus's current stop (served
    `currentStopSequence`, `stopId`) is the later of its position's stop and
    the first stop its trip update still predicts, since the positions feed
    lags the trip updates. The position estimate keeps the position's stop.
  - `ghost_memory`: buses that vanish from the feeds near the end of their
    trip are remembered for a while.
  - `inference`: a timetable-only departure from a terminus gets the bus
    that should run it: one heading there (other direction) or one
    remembered there. On time, or late by the time the bus can be ready.
    Shown only when less than `max_wait` away at the stop; optionally only
    the first per line and terminus, and optionally none while a departure
    of the line from that terminus is live and has not left yet
    (`none_if_waiting`).
  - `missing_bus`: a timetable-only departure whose trip should have left
    its first stop more than `after` ago, with no bus and no forecast on it,
    is `NO_BUS` instead of `NO_RT_DATA` (only while both feeds are fresh). A
    bus about to pass would already be on the feeds: such a time is a run
    that won't come or one a bus makes under another trip id. Rome, 27-28
    Nov 2026: next to a live bus of the same line within 5 min, its own bus
    passed near its time 2-2.5% of the time. Clients may hide it there.
  - `late_buses`: a stop's board looks at trips due there from 90 minutes
    ago on (by the timetable); with this on, also those due up to
    `lookback` ago that have a bus or a forecast, so a bus running over 90
    minutes late is on the board (Rome, 2 Dec 2026: 60s 69 and 95 minutes
    late were missing while on the map and in journeys).
- **Position estimate** (`position_estimate`, per source, off by default):
  Rome's GPS fixes are about a minute old when clients see them (~40 s at
  publication, then kept until the bus's next fix), so buses are drawn a
  few hundred metres behind. With it on, each fix is taken at its own
  timestamp on the trip's shape (`shapes.txt`, `shape_dist_traveled`) and
  moved on for the time since, stop to stop, at the pace buses really keep
  between those stops: the last `recent_buses` through there within
  `recent_window`, else the median at that hour on the previous
  `history_days` days (kept in `data/state/<source>/paces`), else the bus's
  own speed. `lat`/`lon` are then the estimate, with `estimated: true` and
  the fix in `gpsLat`/`gpsLon`; streams get the positions every
  `push_every`. Left as in the feed: fixes more than `off_route_m` from the
  shape, buses within `terminus_m` of their first stop (waiting), fixes
  older than `max_age`. Replayed on Rome's feeds (Nov 2026): 77 m from the
  real position instead of 248 m (median).
  - Stops (`dwell`, `dwell_per_stop`): the stop-to-stop time stays the
    same, but the bus drives faster and stands at each stop: `dwell`
    everywhere, or with `dwell_per_stop` as long as buses stand at that stop
    at that time of day, learned from where their fixes fall (kept in
    `data/state/<source>/dwell`); a stop with few passages is drawn towards
    `dwell` (`dwell_prior_passages`). A fix within `stop_radius_m` of a stop
    is a bus standing there. Fixes more than `max_fix_gap` apart time
    nothing.
- **Route overrides** (`routes`, per source): what passengers call a line
  when it isn't its short name (`friendly_name`, e.g. Rome's `MEA` → `MA`),
  and its colors. Served as `routeFriendlyName`, `routeColor` and
  `routeTextColor`; the short name stays the line's id. `/v1/sources` lists
  the overrides so clients can apply them to journeys from Transitous.
- **Area** (per source, optional): `area: [minLat, minLon, maxLat, maxLon]`
  replaces the bounds of the source's stops in `/v1/sources` (`bbox`) and
  in area queries, for a feed with a few far stops (STA's long-distance
  trains reach Calabria and Vienna).
- **Reshaping** (per source, optional), to serve part of a bundled feed
  under Transitous' ids: `agency` keeps one agency's routes and trips (and
  drops other agencies' realtime entities); `stop_ids` rewrites stop ids
  with a regexp (stops that don't match are dropped); `line_variants`
  serves variant lines under their base name and moves the variant to
  `tripShortName`. BusOne's TPER feed bundles Bologna and Ferrara as
  agencies `b` and `f` with stop ids `b6059`, and names variants `11A`,
  `11B`, `11/`; Transitous has two feeds with stop ids `6059` and line
  `11`: one source each, see `config.example.yaml`.
- **Line scope** (per source, optional): `line_scope: {enabled: true}`
  makes routes with the same short name several lines when they are in
  different places (Toscana's 5 in Pisa, Florence, Livorno...), and keeps
  together one line split into routes (way out and way back, several
  operators). Rules and defaults in `config.LineScope`. Off, a number is one
  line, as before.
- **Archive** (optional): every feed version saved under `data/raw` for
  analysis.

## API

Times are UTC (RFC 3339). Field names follow MOTIS where one exists. Ids are
Transitous's: every stop, route and trip id carries its source's prefix (the
`transitous_feed_id`, else the source id), so clients never name a source.
Tramite finds the source from the prefix; an id no source covers is a 404.

- stop `it-Lazio-Rome_71527`
- line `it-Lazio-Rome_85`: what passengers call it, the short name; covers every GTFS route with that short name. With `line_scope`, a number that is several lines has an id per line, `it-Toscana-AT_5@1324` (its smallest route_id); `it-Toscana-AT_5` still names every 5. Buses, board rows and trips carry their `lineId` and `destinationId`
- destination `it-Toscana-AT_<stop_id>`: where a line's trips end (last stops within 300 m are one), with the destinations `along` it (a run that ends earlier on the same way)
- shape `it-Lazio-Rome_<shape_id>`: a trip's path, simplified to 3 m (trips carry their `shapeId`)
- route `it-Lazio-Rome_<route_id>`: one GTFS route exactly
- trip `20261113_14:33_it-Lazio-Rome_0#2384-15` (service date, start, prefix, GTFS trip_id)

| Endpoint | |
|---|---|
| `GET /v1/sources` | what Tramite covers (`idPrefix` per source, `bbox` of its stops), timetable version, feed freshness |
| `GET /v1/stops/{stop}/departures?n=20&window=2h` | a stop's board: its departures, and the arrivals of the trips that end there (see [Arrivals](#arrivals)). Optional `from`, `perLine`, `lines`, `to`: see [Board options](#board-options) |
| `GET /v1/stops/{stop}/departures?trip={trip}[&line={line}]` | one trip's row at that stop, whatever its state (bus already past, departure gone): for following a ride; at the stop where the trip ends, its arrival. A trip id from another timetable version is matched by run (its date and start minute, the stop, and `line` when given) |
| `GET /v1/trips?number={number}[&source={id}]` | today's runs with that trip number (`trip_short_name`, e.g. a train number), and yesterday's still running; each a whole trip as below |
| `GET /v1/trips/{trip}[?line={line}&stop={stop}]` | a whole trip: every stop in order with its times, and its bus. `stop` (a stop it calls at) and `line` let a trip id from another timetable version be matched by run; without `stop` such an id is a 404 |
| `GET /v1/lines?number={number}&near={lat},{lon}[&within=5000]` | the lines with that number (or friendly name) with a stop within `within` metres (at most 50000), nearest first: id, colors, distance, live buses, destinations |
| `GET /v1/lines/{line}` | one line: its destinations, each with its share of trips, the destinations along it, its usual path (`shapeId`) and stops. A number that is several lines is a 404: use the line's own id |
| `GET /v1/lines/{line}/vehicles` | live buses of a line |
| `GET /v1/shapes/{shape}` | a path to draw: `points` (encoded polyline) at `precision` 6, as MOTIS sends leg geometry |
| `GET /v1/routes/{route}/vehicles` | live buses of one GTFS route |
| `GET /v1/vehicles?bbox=minLat,minLon,maxLat,maxLon` | live buses in an area, all sources |
| `GET /v1/stream` | SSE stream (publish/subscribe, below) |
| `POST /v1/stream/{id}/topics` | add/remove topics of an open stream |
| `GET /v1/sources/{source}/gtfs-rt/trip-updates.pb` | upstream TripUpdates plus inferred departures (`inferred:<trip>` entities), e.g. for MOTIS |
| `GET /v1/places/autocomplete?q=…&near=lat,lon&lang=it&session=<id>` | place suggestions while typing (place search, below) |
| `GET /v1/places/{id}?session=<id>&lang=it` | the position of a suggestion picked |
| `GET /healthz`, `GET /readyz` | liveness; ready once every timetable is loaded |
| `GET /metrics` | OpenMetrics (feed age, fetch lag, stale feeds, SSE clients, ...) |

### Publish/subscribe

A client keeps **one** stream open and changes what it follows:

1. `GET /v1/stream`: the first event is `event: hello`, `data: {"id": "<stream id>"}`.
2. `POST /v1/stream/{id}/topics` with `{"add": [...], "remove": [...]}`: 204 when applied. Each
   added topic gets its current state right away, then an event whenever it changes. 404 when
   the stream is gone (open a new one and subscribe again).

Topics:

| Topic | Event | Data |
|---|---|---|
| `departures=<stop>[,<n>][,window=<duration>][,from=<time>][,perLine=<n>][,lines=<a>;<b>][,to=<stop>]` | `departures` | the stop's board; options (in any order) as in the GET endpoint, same defaults and limits; `lines` separated by `;` |
| `departures=<stop>,trip=<trip>[,line=<line>]` | `departures` | that trip's row at the stop |
| `trip=<trip>[,line=<line>][,stop=<stop>]` | `trip` | the whole trip |
| `line=<line>` / `route=<route>` | `vehicles` | buses of a line / route |
| `bbox=<minLat>,<minLon>,<maxLat>,<maxLon>` | `vehicles` | buses in the area |

Events carry `{"topic": "<as subscribed>", "data": <same JSON as the GET endpoint>}`. A heartbeat
comment every 20 s. Topics can also be given as query parameters of `GET /v1/stream`
(`?departures=…&line=…`) for a first set. At most 200 topics per stream.

JSON endpoints send an `ETag` and answer `If-None-Match` with 304, and are
gzipped when the client accepts it.

### Departure fields

| `realTime` | `departureTimestampReason` | `vehicle.started` | Meaning |
|---|---|---|---|
| false | `NO_RT_DATA` | | timetable only |
| true | `PREDICTED` / `PROPAGATED` | false | live, bus waiting at the first stop |
| true | `PREDICTED` / `PROPAGATED` | true | live, bus on its way |
| false | `INFERRED` | | a known bus should run it; late when `departure` > `scheduledDeparture` |
| false | `NO_BUS` | | timetable only, and the trip should have left its first stop already with no bus on it (`missing_bus`) |

`PROPAGATED`: the delay of an earlier stop carried forward, to a stop the
feed leaves out or marks as having no data (Rome: the last stop of nearly
every trip). For `INFERRED`,
`vehicle.id` is the bus expected to run the departure. A board's rows
carry no bus position: `vehicle` has `id`, `started`, `currentStopSequence`,
`currentStatus` and the occupancy only, so a board changes only when a time
does or a bus passes a stop. Positions (`vehicle.lat`, `lon`, `bearing`,
`timestamp`, and `estimated`, `gpsLat`, `gpsLon`) are in one trip's row at a
stop (`?trip=`), whole trips and the vehicle endpoints and topics. Each row
has `arrival`/`scheduledArrival` too (same delay as the departure).

#### Board options

All optional; without them the board is as above. Bad values are a 400 (on
the GET endpoint, and when subscribing to the topic).

    GET /v1/stops/{A}/departures?lines=51,85&to={B}&from=2026-12-03T11:24:00%2B01:00&window=30m&perLine=2
    topic: departures={A},lines=51;85,to={B},from=2026-12-03T11:24:00+01:00,window=30m,perLine=2

- `lines`: only rows of these lines (`routeShortName`, case ignored), at
  most 50. Comma-separated on the GET endpoint, `;` in a topic.
- `to` (a stop id of the same source): only trips that call at that stop
  after this one (the first call there after it, on loop lines too), let
  passengers off there (`drop_off_type` not 1) and are not cancelled or
  skipping it there. A trip ending at this stop never matches. Each row
  then has `"to": {"arrival", "scheduledArrival"}`: the arrival there, by the
  same rules as any row's time (an inferred delay carries on to it as in a
  trip). `realTime`, the reason and `vehicle` are the row's own. Without
  `to` there is no `to` field.
- `from` (RFC 3339, at most 24 h from now): the board starts there instead
  of now. Rows at the stop before it are left out; `window` and `perLine`
  count from it. Every other rule (gone, cancelled, lookback, inference,
  `NO_BUS`) still goes by now.
- `perLine=N` (default 0): after the window, each line gets more rows,
  up to 24 h from `from`, until it has N. A line is its `routeShortName`
  with `to`, else `routeShortName` and headsign. Only rows you can take
  count and are added (not cancelled, not an arrival only); none are made
  up, so a line with fewer trips has fewer rows. A line that already has N
  in the window gets nothing more. `n` applies to the final list.

#### Arrivals

A board also lists the trips that end at the stop, for whoever gets off
there. Nothing leaves, so such a row has `arrival` and `scheduledArrival`
(live, propagated or inferred as at any other stop, else the timetable) and
no `departure` or `scheduledDeparture`: both fields are absent from the
JSON. Every other field is as on a departure's row: `realTime` and
`departureTimestampReason` (table above) are about the arrival; `vehicle`,
`cancelled` and `NO_BUS` come from the trip's state as at its other stops.
The board's window, its 90-minute lookback (and `late_buses`' longer one),
its order and when a row is gone (30 s after its time) go by the time at
the stop: the departure, or the arrival on such a row. A trip whose last
stop lets nobody off (`drop_off_type` 1) is not listed there; its
`pickup_type` there doesn't matter. A trip's row at its last stop
(`?trip=`, topic `departures=…,trip=…`) is its arrival the same way. The
whole trip (`/v1/trips/{trip}`) keeps all four times at every stop.

`tripShortName` (departures, trips, vehicles; absent when empty) is the
feed's `trip_short_name`, as MOTIS names it: the train number on
Trenitalia (`12694`), an internal run code on Rome's buses. Clients decide
when to show it.

### Trip fields

A trip answer has the trip once (`tripId`, `gtfsTripId`, `routeShortName`,
`tripShortName`, `headsign`, `tripFrom`, `tripTo`, `vehicle`, `cancelled`, ...) and
`stopTimes`: one entry per stop in order, with `stopId`, `name`, `lat`,
`lon`, `stopSequence`, the four times, `realTime`,
`departureTimestampReason` and `cancelled` (that stop is skipped). Stops the
bus has passed (`stopSequence` < `vehicle.currentStopSequence`) are on the
timetable. A stop on the trip twice is listed twice. An inferred trip is
`INFERRED` at every stop, with the delay of its first.

`vehicle.occupancyStatus` (and on the vehicles endpoints): how crowded the
bus is now, GTFS-RT `OccupancyStatus` names (`EMPTY`,
`MANY_SEATS_AVAILABLE`, `FEW_SEATS_AVAILABLE`, `STANDING_ROOM_ONLY`,
`CRUSHED_STANDING_ROOM_ONLY`, `FULL`, `NOT_ACCEPTING_PASSENGERS`). Only when
the feed reports it (in Rome about half the buses), never for an inferred
bus. `occupancyPercentage` when the feed gives one.

### Place search

Optional (`places:` in the config): suggestions while typing, from a
provider (Google Places API New for now), within its free monthly
allowance. Off without a provider or without its key (in the environment
variable `api_key_env` names, `TRAMITE_PLACES_API_KEY` by default).

- `autocomplete`: `{"attribution": "Google Maps", "results": [{"id":
  "google:ChIJ…", "name": "Colosseo", "subtitle": "Piazza del Colosseo,
  Roma", "kind": "place|address", "distanceMeters": 850}]}`. No positions:
  show `attribution` with the results.
- `places/{id}`: `{"id": …, "lat": …, "lon": …}`. Send the same `session`
  as the search: it ends the session, and Google then bills only this
  lookup (the search's suggestions are free).

Errors are `{"error": "<reason>"}`:

| Status | `error` | |
|---|---|---|
| 501 | `unavailable` | no place search on this server |
| 503 | `quota` | monthly allowance used up (`Retry-After`: until the next billing month, Pacific time) or the provider refused (`Retry-After: 60`) |
| 429 | `rate_limit` | this client asked too often (`per_ip`; `Retry-After`: end of the minute or UTC day) |
| 502 | `upstream` | the provider failed |
| 404 | `not_found` | no such place |

Tramite counts what Google bills, persisted in `data_dir/places/usage.json`:
every suggestion request until its session ends with a lookup (abandoned
searches stay counted), and every lookup. It stops at `monthly_limit`
(9,500 of each by default, Google gives 10,000 free). Set daily caps on
the key in the Google Cloud console as well, as a second fence. Metrics:
`tramite_places_requests_total`, `tramite_places_billable`.

## Running

```bash
cp config.example.yaml config.yaml
just run
```

Docker: the image reads `/config/config.yaml` (`TRAMITE_CONFIG`) and keeps
data in `/data`:

```bash
docker run -p 8080:8080 -v ./config.yaml:/config/config.yaml:ro -v tramite-data:/data \
  git.marcorealacci.me/marcorealacci/tramite:latest
```

Set `data_dir: /data` in the config used in the container.

Replaying archived feeds: serve the files over HTTP, point the config at
them and start with `-clock 2026-11-13T14:43:50+01:00` so "now" is when they
were recorded.