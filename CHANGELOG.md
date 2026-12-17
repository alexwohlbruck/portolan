# Changelog

Notable changes per release. Portolan is pre-1.0: the drawn geometry is
still allowed to move between minor versions, and when it does it is said
here plainly — a downstream renderer that pins pixel diffs cares about
that more than it cares about the API.

## 0.8.0

### ~10x faster generation pipeline and smoother curves

Geometry moves subtly in this release: under-tessellated curves are infilled with centripetal Catmull-Rom splines, and pinched junction V-corners in `FAIR` retry with a bounded cubic Bézier.

- **Map matching (`MATCH`) ~15x faster.** Replaced per-pair Dijkstra and `map[[2]int]walkRes` lookups in Viterbi with lazily cached single-source bounded Dijkstra (`walkAllFrom`/`reachFrom`), forward-push DP over dense epoch-stamped arrays with `worstBest` early-out, pipelined bounded-window candidate precomputation, 4-byte DP backtrack storage, cached per-pattern convergence bonuses, and snapshotted `pieceLayer`/`pieceClass` on `trackGraph`.
- **Spatial index (`internal/geo`).** Added a flat 2D CSR grid layout for city-scale extents (`≤ 2M` cells, automatic sparse map fallback for continental extracts), `Grid.NearProject` with exact `ceil(reach/cell)` scan radius, a zero-allocation short-line fast path (`≤ 32` vertices) and multi-cell fallback in `lineIndex`, and work-stealing `ParForAll`.
- **Yard detection (`internal/yards`) ~10x faster.** Replaced `hullOutline` distance-field stamping with direct squared-distance mask stamping and parallelized per-track scoring, per-region hull/steel builds, and entrance/centerline generation.
- **`SPLIT`, `ShapeFidelity`, and I/O.** Added dirty-edge caching across `Split`'s `refineEdges` passes, collapsed `edgeTwins` to a single `NearProject` pass, switched `ShapeFidelity` to `ProjectArcCapped` + `ParForAll`, replaced `osm.LoadWithService`/`LoadStreets` with a streaming single-pass `json.Decoder`, overlapped GTFS/OSM loading and async debug sidecar writes, and tuned `sync` child `GOMAXPROCS` + `PORTOLAN_NO_DEBUG=1` for global rebuilds.
- **Curve smoothing (`FAIR`).** Added `infillCurves` (adaptive centripetal Catmull-Rom subdivision on sparse curves with pinned endpoints and deviation clamping) and lowered `FAIR`'s cubic Bézier retry threshold from `25°` to `10°` with a `25 m` proximity bound to smooth pinched junction V-elbows (such as the `M` at Bowery).

## 0.7.1

### Sync preflight no longer overwrites rail extracts with sparser cuts

- **`feedPreflight` only borrows from enclosing windows.** Candidate rail extracts must now have a configured `bbox` covering the feed's window (within 0.05° slack), preventing unrelated metro extracts with unclipped continental overlays (e.g. Dallas/Brownsville) from matching on file extent alone.
- **Never replace an extract with fewer ways.** A single streaming pass (`railStats`) counts distinct features intersecting the target window alongside extent coverage, skipping empty cuts or any candidate with fewer in-window ways than the feed already has.

## 0.7.0

### Lines stay on their own track where the shape leaves it

Geometry moves in this release, on rail, tram and ferry.

A route's published shape and the mapped track disagree in a handful of
recurring ways, and each one drew a line where no train runs. They are
handled where they arise:

- **Gaps are walked from the right end.** A bridge across a stretch the
  matcher could not place is laid along real track from the piece already
  ridden, and only as far as the shape goes. Santiago's Line 4 rode out a
  siding and back at every gap; FGC's Llobregat trains crossed the Gornal
  S-curve twice; Vienna's U2 reversed 1.3 km out of Schottentor.
- **Shapes that are only station-to-station chords are walked between
  stations.** Montreal's metro publishes straight lines; the line now
  follows the tunnel.
- **Terminals end where the shape ends.** Mexico City's Toluca train ran
  8 km past its last stop at full service. Where trips disagree about a
  shape's ends, the widest pair is the terminal (LA's E Line to Santa
  Monica).
- **A tram does not leave its rails.** A streetcar pattern that fails to
  match while its route has patterns that pass is a diversion or a
  replacement bus filed under the tram's route id (Toronto's 507 shuttle
  along Lake Shore) and is not drawn. A trackless stretch over 400 m in a
  pattern that does match is left open.
- **A rare variant that fails does not fail the route.** A rail pattern
  carrying under a tenth of its route's trips that fails the match gate,
  while the rest pass, is a depot run or a one-off and is dropped with a
  log line.
- **Ferries ride lanes only as far as their shape does**, and are not
  counted as bridged track.
- **A mistyped route rides the track it has.** A route with no track of
  its own class in the extract (Santiago's Metrotren, typed tram) takes
  the class it does have, without the long-chord penalty.

Every match now logs how much of the matched length rides more than 25 m
off its own shape and how much is bridged. `chart --max-off-shape <pct>`
turns that into a gate, for feeds whose shapes trace the track.

### Bus stops stand on their OSM poles

The corrected export renamed stops from OSM but kept the feed's
coordinates, so a misplaced stop sent riders to the wrong corner: Via's
Boulder HOP files Folsom & Goss 67 m up the block. A bus stop matched to
an OSM pole now takes the pole's position, when the pole stands on the
right of the buses that call there and within 25 m along the street.

Both limits are measured. Taking every matched pole put 42 stops on the
wrong side of the street for 9 it fixed, checked against live bus
positions in New York, Denver and Philadelphia: a name finds the other
direction's pole as readily as this one's. And an agency that moves a
stop across an intersection leaves the old pole mapped, so past 25 m the
feed is right more often than the pole.

A coded pole farther along is still taken when a neighbouring feed files
the same stop code on it. `sync` passes each build its overlapping
neighbours as `--peer-gtfs`, and RTD's copy of four HOP stops puts them
on their poles. Three such stops and none the other way show the feed
misplaces stops, and its remaining coded poles are believed too, which is
what moves Folsom & Goss.

### Tram stops stand on their platforms

A tram stop the feed files off its platform moves onto it in the
corrected export. Charlotte's Gold Line files seven of its stops 11 to
43 m up the street from the platforms riders board at. The stops extract
now carries the outline of every platform mapped as a way, and a tram
stop more than 10 m from any outline moves just inside the nearest end of
the one platform along its own track within 45 m. Two platforms as near
as each other, or none along the track, and it stays.

Feeds are mostly right already: 228 of TriMet's 234 tram stops and 84 of
RTD's 95 are on their platform, and neither moves more than two. Extracts
fetched before this have no outlines and move nothing until refetched
(`tools/feed.sh stops <feed>`).

## 0.6.4

### Bus stops take OSM names without a street layer

Bus stop names came from OSM only in feeds with a street layer, because
buses that cannot be drawn were never loaded: 505 bus feeds kept their
GTFS names, and bus-only feeds with an empty rail extract failed to build
at all. With a stops extract, buses now load for naming whether or not
they draw. A build that draws no lines is stamped `undrawn` in the sync
state instead of failing at tiles, so it is not rebuilt every run.

## 0.6.3

### Builds with nothing to draw skip the rail pool

An intercity bus feed without a street layer (FlixBus, Megabus) draws
nothing, yet its build still loaded a nationwide rail extract and
detected yards across the country, peaking above 8 GB. The feed now loads
first, and a build with no drawable patterns drops its rail, yard and
street ways: FlixBus builds in 6 seconds at 1.1 GB, exporting the same zip.

## 0.6.2

### Windowed builds load only the track near their window

A build with a window kept every rail, yard and street way in its extract,
however far away. A group that overlays Amtrak inherits Amtrak's
nationwide rail extract, so the Atlanta group detected 7,194 yards across
the country to draw a 0.12 deg² window: it peaked at 7.2 GB and took five
minutes. Ways more than about 5 km outside the window are now dropped
after the projection frame is taken, so the drawn output is byte-identical
and the same build peaks at 1.1 GB in 31 seconds.

## 0.6.1

### Bus lines keep their own vertices

0.6.0's excursion mending measured every bus line at 5 m and then drew
the measuring samples, so every bus shape came out five to twelve times
its size: Capital Metro's exported shapes.txt grew from 121 MB to 629 MB,
importing it took barrelman past 9 GB, and regional group builds peaked
at 8–12 GB. A line now keeps its own vertices and only a mended detour
takes the shape's.

## 0.6.0

### Ferries ride OSM's ferry lanes pier to pier

Ferries were map-matched sample by sample against shapes that are often a
few straight chords between piers, and came out looping: NYC Ferry's
St. George route drew 315 km for a 28 km trip. Each trip is now routed
stop to stop over the ferry lanes, with lane ends that OSM leaves a few
metres apart at a terminal joined first, and a walk that tours round
piers the boat skips is refused. In NYC Ferry, NY Waterway and Seastreak,
90 of 92 trips ride lanes pier to pier; the other two, New Bedford to
Vineyard Haven, have no lane in OSM and follow their shapes.

### Bus lines stay on the streets their shapes drive

Matched against the production NYC extracts, 62 of 275 MTA Bus paths and
124 of 284 MTA NYCT paths stayed within 40 m of their own GTFS shape end
to end. Three causes: the rail convergence pull dragged express buses off
the expressway onto a service road beside it; nothing priced a step
between samples by the street distance it covered, so a side street a
few metres nearer the shape could win; and whole-piece matching ran past
terminals and backed up pieces after a gap. Street matching now has no
convergence pull and charges each step the difference between street
distance and shape distance, and bus lines are cut at their terminal
stops, have out-and-back spurs removed, and have any stretch more than
40 m off the shape replaced by the shape itself. Now 206 of 275 MTA Bus
and 232 of 284 MTA NYCT paths stay within 40 m end to end. Rail matching
is unchanged.

`tools/match_audit.py` measures all of this from the build's paths dump,
the feed and the extract, trusting nothing in the pipeline.

### OSM stop names reach the planner, and bus and ferry stops get them

A station's OSM name only ever reached its map label: the corrected GTFS
export left stops.txt alone, so the planner, departure boards and route
lists kept the feed's names. The export now writes each renamed stop's
OSM name into stops.txt. Bus stops, which draw no stations, are matched
too, under stricter rules than stations because a corner's poles sit
metres apart: the names must agree on both sides. Ferry stops tagged
`ferry=yes` now class as ferry instead of bus, and the stops extract
gains bus stops and platforms. Numbers no longer abbreviate longer
numbers ("4" for "42nd"), and contractions ("Blvd", "Pkwy") pair with
their full forms.

## 0.5.4

### `sync check` fetches the zips a feed actually reads

`sync check` saved each download as `data/gtfs/<key>.zip`. A few curated
feeds read a file with another name: wmata reads `dc.zip`, la-metro-rail
`la.zip`, barcelona-tmb `barcelona.zip`. Their downloads went to a file
nothing read, so those feeds never picked up new schedules. Downloads now
go to the file the feed's `gtfs` entry names.

A check also downloads a feed again when its zip is missing, even when
the upstream sha hasn't moved. Patch and global runs plan only feeds that
changed, so a zip lost from the workspace was never rebuilt and never
mentioned again. Now the next check restores it and builds the feed.

A feed with no `onestop` id and no zip on disk is now an error on every
check instead of a quiet skip. Nothing can fetch it, so it stays off the
map until someone places the zip by hand.

## 0.5.3

### A failed group no longer takes its members off the map

The world index leaves out a group's members because the group draws
them. It did that even when the group had no pyramid, so one failed group
build removed every network in it. Chicago's group failed, and CTA, Metra
and South Shore were on no map, although all three had pyramids of their
own. Boston, St. Louis, San Diego, Denver and Toronto were missing the
same way. Now a group with no pyramid hides nothing.

### Every run names the feeds that are on no map

After writing the index, sync lists every feed whose GTFS is on disk but
that nothing draws, in the log (`undrawn:`) and in RESULT (`undrawn`). It
does this on every run, so a feed lost to an older failure is reported by
whichever run comes next.

### Group extracts are clipped to the group's window

A group whose rail extract did not cover its window merged its members'
and overlays' extracts whole. Amtrak's is the whole US rail network, so
every group charted against about 371,000 ways, and the larger ones were
OOM-killed. The merged rail and stops extracts are now cut to the group's
window. A group's existing merged extract is kept until it is deleted.

### A missing streets source no longer fails a group

A group that merges several members' street extracts failed preflight if
any one of them was missing. Now the missing one is logged and skipped,
and that member's buses are left out, as they would be for a standalone
feed with no streets extract.

## 0.5.2

### Pyramids go live whole

`sync` cuts each pyramid beside the live one, in `--tiles/.next-<key>`, and
swaps it in with one atomic rename once every tile and manifest is written.
A build that fails or is killed partway no longer leaves the served pyramid
half old, half new. Unchanged tiles are hard-linked from the live pyramid,
so they keep their mtime. Every tile write is atomic, `portolan tile` too.

### `--tile-hook`

`sync --tile-hook '<command>'` runs a shell command on each new pyramid
before the swap, with `PORTOLAN_FEED`, `PORTOLAN_TILES` and `PORTOLAN_LIVE`
set, for a consumer that post-processes tiles to publish them in the same
swap.

## 0.5.1

### Ribbons name the OSM ways under them

Every ribbon feature carries `ways`: the comma-separated OSM way ids of the
track it draws, in order along the segment. A consumer that lifts ribbons
onto bridges or sinks them into tunnels can look up exactly those ways
instead of matching the smoothed ribbon against nearby track by shape.
Gap bridges carry none. Bus ribbons carry their street ways.

### Shared services no longer merge corridors across levels

Two corridors on different levels (an el over a subway) were kept apart
only when they shared no route. One shared service was enough to fuse them
into one ribbon. Now they merge across levels only when they carry exactly
the same routes. New York's subway draws the same as before. The LIRR
junction east of Jamaica, where tracks cross on flyovers, regroups over a
few hundred metres.

### A missing stops extract is reported

A feed whose config names a stops extract that is missing or empty on the
build host used to build without a word, shipping stations with no `osm`
ids and the feed's own names. It now logs a `WARNING`, so an unjoined
pyramid shows up in the build log instead of in a downstream app.

### Bus-only operators can be drawn

`chart` loaded the rail extract and stopped if it held no regular-service
ways, before it ever read the street extract. A bus-only operator has no
rail by definition, so its extract is legitimately empty and the build
died with "no regular-service rail ways" no matter how good its streets
were — every bus-only agency was unbuildable. A US-wide run hit this on
192 feeds: Pace, COTA, Omaha Metro, PVTA, Corpus Christi and most other
city bus systems.

Streets now load before that check, and the check fails only when there is
neither rail nor streets to draw on.

The projection frame still comes from the rail pool alone. Letting streets
into `FrameOf` would shift every emitted coordinate in every existing build
by rounding, and `sync patch` must stay byte-identical to `sync global`.
The frame falls back to the streets only when the rail pool is empty — the
one case where there is nothing else to centre on, and by construction a
case no existing build is in.

## 0.5.0

### Fare gates, said out loud

A router decides whether a rider can walk between two stations and carry
on, and almost every router infers that from geometry, because most feeds'
transfers.txt is incomplete. For a gated railway the inference is wrong in
a way that costs money: Borough Hall and Jay St-MetroTech are 240 m apart
and the MTA deliberately does not connect them — you leave the paid area
and pay again — so a router that links stations by proximity offers the
walk as a free change and hides the one-fare alternative, which in that
case is no slower at all.

GTFS already has the answer: `transfer_type=3`, "Transfers forbidden
between routes at these stops". It is under-used because writing one row
per unconnected pair by hand is absurd, so portolan derives them:

```json
"transfers": { "forbid_undeclared": true }
```

Every pair of GATED stations (metro, rail, funicular, monorail) within
walking distance that the agency's own transfers.txt does not connect is,
by the agency's own account, not a transfer. On the MTA subway feed that
keeps all 613 declared transfers and adds 278 prohibitions.

Bus, tram and ferry pairs are left alone: an undeclared walk between two of
those is settled by the tariff's transfer window, not by a gate.

`allow` and `forbid` lists state individual pairs by hand where derivation
misses one. A prohibition beats a transfer from any source, including the
feed's own row — a curator forbidding a declared pair is correcting the
feed, which is what the file is for.

Off by default: it is only safe for a feed whose transfers.txt is complete,
and asserting that is a curator's call.

### Curated fares for feeds that publish none

GTFS has carried fares since the beginning and most agencies publish
neither v1 nor v2. The MTA is the extreme case: not one of its seven feeds
ships a single fare row, so a router reading them prices a trip across New
York at nothing at all.

A curation document can now state the tariff, and the exported feed carries
it as standard Fares v2:

```json
"fares": {
  "currency": "USD",
  "price": 3.00,
  "transfer": { "count": 1, "minutes": 120 }
}
```

That renders `fare_products.txt`, `fare_leg_rules.txt` and — where a free
transfer is allowed — `fare_transfer_rules.txt`. The transfer rule is the
load-bearing one: a router that reads v2 groups an itinerary's legs into
fare transfers, so the rule decides how many times a rider pays, not just
how much a leg costs.

Deliberately a FLAT fare with an optional free-transfer window, which is
what the missing-fare feeds overwhelmingly charge. Zone, distance and
time-of-day tariffs stay the agency's to publish: too big to hold by hand,
too easy to hold wrongly. A curated tariff replaces whatever fare tables the
feed shipped; a feed with no `fares` block passes its own through untouched.

`style/mta-subway.json` carries the MTA's tariff.

## 0.4.11

### The same maps, faster and in less memory

A performance pass over the whole pipeline with one rule: every output —
GeoJSON, sidecars, tiles — stays byte-for-byte what it was. A NYC subway
chart runs ~16% less CPU; tiling holds one tile in memory instead of a
whole zoom level (half the tiler's peak on a city, far more on a metro
group's z18); the service calendar is parsed once per build instead of
three times; and a stale extract's coverage scan reads the one candidate
the ranking picks instead of every extract in the registry. Retained GTFS
ids no longer pin their whole CSV rows, and a chart child's log is no
longer buffered unbounded in the sync parent.

One deliberate exception to "byte-for-byte": station centroids now sum
their platforms in sorted stop order. They previously summed in Go map
order, which wobbled the last float digit run to run — the same build
could emit two different stations files, and sync's unchanged-tile
detection saw phantom changes. Output is now one canonical byte stream
across runs; coordinates move by at most one ulp against any prior run.

### The stop matcher reads abbreviations and forgives rail classes

Two gates in OSM stop matching were dropping stations whose OSM object sat
in plain sight. On the New York subway they cost 29 of 380 stations their
id, W 4 St-Wash Sq among them — eight lines, the busiest interchange in the
system, and the tap that opens it had nothing to open.

The name gate could not read an abbreviation. A feed that shortens every
word and an OSM name that spells every one out share no token at all:
"W 4 St-Wash Sq" against "West 4th Street–Washington Square" scored 0.000
where the 88 m between them demanded 0.126. Only a rare proper noun
survived the difference, which is why Christopher St-Stonewall matched at
99 m while W 4 St failed at 88, and why every casualty was a numbered
street. Tokens now pair one-to-one, exact spellings first and prefixes
after, so a stub never consumes the token its own full form was waiting
for. A prefix pairing is credited the lesser of the two words' weights,
which is what keeps a promiscuous "w" cheap without a rule about stub
length. No word list is involved: abbreviation is prefix truncation in
every language portolan draws.

The class gate demanded the feed and OSM agree on which rail class a line
is. They routinely do not, and neither is wrong — the MTA files the Staten
Island Railway as `route_type` 2 (regional) and OSM maps it
`station=subway` (metro), because it is legally a railway and operationally
a subway. All 21 SIR stations went unmatched with their nodes 19-28 m away
under identical names. `metro`, `regional` and `tram` now count as
agreement that it is rail, at a ranking penalty small enough to lose to
real distance but enough that a stop of the station's own class wins
whenever both are in reach. Bus, ferry and aerial stay hard-gated.

Replayed against the real New York extract, misses fall from 29 to 1 — a
station the feed leaves unnamed. Every newly matched pair is its own name
spelled out, at 0-6 m, and the weakest-evidence match in the set
("8 St-NYU" to "8th Street–New York University", 92 m) is correct.

Ids only, for NYC: it keeps `"osm_stop_names": false`, so no drawn label
moves. Cities that opt into renaming will adopt OSM spellings for stations
that previously had no match.

**Requires a tile rebuild** — existing pyramids keep the ids they were
built with.

## 0.4.10

### Clipped extracts keep their geometry

0.4.6 taught a feed whose window reaches past its rail extract to clip that
extract down to the window. The clip decoded each feature into a struct that
embedded `feature` alongside a second field also tagged `"geometry"`; Go
resolves that collision in favour of the shallower field, so the embedded one
stayed nil and every clipped feature was written back out with
`"geometry": null`. The extract carried the right ways and no shape at all.
The chart then found nothing it could draw, and either failed the feed with
"no regular-service rail ways" or wrote an empty collection.

On a global run this took out two thirds of the fleet: 2,746 of 4,262 feeds
charted empty. Only clipped feeds were affected, which is why the large
metros — whose windows already sat inside their extracts — kept drawing
normally and hid the scale of it.

### A feed with no covering extract draws what it has

Preflight used to fail a feed outright when its window reached past its rail
extract and nothing else in the registry covered the remainder. That is the
normal case for continental carriers, whose windows are larger than any single
extract in the registry, so the feeds most in need of a railroad were the ones
refused one. It now says so in the log and builds from the extract it has: a
partial railroad beats no map.

### The MTA's directions carry their sign names

The direction curation added in 0.4.9 is now filled in for the MTA, whose feed
publishes no `directions.txt`.

## 0.4.9

### Directions can be named the way the signs are

A board reading "Woodlawn" makes a rider work out which way that is; the sign
they are standing under says UPTOWN. GTFS carries `direction_id` — an opaque
0/1 — and nothing that says what it means. The `directions.txt` extension
exists and 367 of the 1499 feeds in the fleet publish one, but the MTA does
not, and the vocabulary of those that do is agency-chosen and ragged
(`NORTHBOUND`, `Inbound`, `Loop`, `CIRCULATOR`, one feed with `Inound`).

So it is curation, like colour. A style document's agency, route or stop entry
takes a `directions` map of `direction_id` to the name on the sign. An agency
naming covers every route it runs and a route naming beats it, so an operator
says Inbound/Outbound once while the MTA lets the L say "8 Av"/"Canarsie"
where the Lexington Avenue lines say "Uptown"/"Downtown". Documents layer per
direction_id, so a city naming direction 0 keeps what the global document said
about direction 1.

The corrected feed now carries `directions.txt`. A feed with none gains one; a
feed that publishes one has the named rows replaced and every other row and
column kept. A pair nobody named is left out rather than guessed — a board
showing the wrong compass point is worse than one showing none. The console's
Style page edits them alongside colours and names.

**Consumers**: the corrected GTFS gains a `directions.txt` wherever a
direction is named. Nothing else in the output moves.

## 0.4.8

### A widened feed borrows its extract from the right place

0.4.7 cut Metro-North's rail extract from a national intercity **bus**
network's, and the build died with `no regular-service rail ways`. Candidates
were ranked widest-window-first, on the reasoning that one source covering the
whole window beats several covering corners — but the widest window in the
registry belongs to a continental bus operator, which covers everything and
contains no railway at all.

A feed now borrows from a group it is a member of before anything else: that
extract covers every member by construction and carries the same kind of
railway, which no other test here can check. Failing that it takes the
*smallest* covering extract, since a minimal superset of a feed's own window is
far likelier to be the regional railway it runs on than some continental
network that happens to enclose it.

## 0.4.7

### The corrected window now reaches the build

0.4.6 computed each feed's corrected window and then discarded it. A patch run
for Metro-North and LIRR reported `registry rewrite: no` and skipped both feeds
as clean, leaving them drawn exactly as short as before.

`plan.RegistryChanged` is only ever set from group diffs, and that flag is what
makes a run write the registry *and re-parse it into the config every build
reads*. With it false the run re-read the old file, the widened window never
reached the chart, and the build fingerprint never moved. A widened window now
sets it, and a widened feed joins the changed and affected sets — its clip moved
even though its zip did not, so its own build and any group drawing it are both
stale.

**Consumers**: 0.4.6 shipped the window fix inert. This is the release that
makes it take effect, so the rebuild it asks for is still owed.

## 0.4.6

### The global build now covers each feed's own data

A global build was not global. Metro-North came out with 25 of its 114
stations — everything past Yonkers missing — and LIRR with 44 of 127,
clipped well short of Montauk. No error was raised for either.

A feed's `bbox` is the Overpass window *and* the shape clip. The eight
original New York entries, authored when portolan drew only New York City,
all carry `[-74.26, 40.49, -73.7, 40.92]`. For the subway, the ferries, the
tram, the AirTrain and the city buses that window is right. For the two
regional railroads it is not: only 20 of Metro-North's 114 stops fall inside
it. Groups have always taken their window from measured data; nothing did the
same for a plain feed, so a hand-authored window stayed wrong forever and
clipped the railroad away in silence.

A measured feed's window is now grown until it contains the feed's own
shapes. It only ever grows, and only when the window genuinely fails to
contain the data — containment is judged without the margin, since adding
slack first would nudge nearly every feed in the registry by a hair and every
nudge is a rebuild. A widened feed is repointed onto its own
`build/<key>-rail.geojson` so cutting an extract to the new window cannot
overwrite a fixture other feeds still read, and `feedPreflight` cuts that
extract from any registry extract that covers the window — clipped, not
merged, because the Northeast Corridor's extract is 166 MB and a feed that
swallowed it whole to reach its own corner would chart as heavily as the whole
corridor. Sync still never calls Overpass. The run logs every window it
corrected; silence is what let this sit.

**Consumers**: nothing already built changes. A feed whose window was too
small draws more of itself once rebuilt, and its station count rises.

## 0.4.5

### A stop matches the station, not the rails

`MatchOSMStops` scored candidates on distance and name similarity alone,
with no term for what kind of OSM object a candidate was. A `stop_position`
— a point on the track where a train halts — carries the station's name and
sits metres from the station node, so the winner was whichever the feed's
coordinate happened to land beside. Clark St, with one station node and two
stop_positions, matched the station; Jay St–MetroTech, with two station
nodes and six stop_positions, matched a stop_position. Downstream that is
the difference between calling a place a subway station and calling it a
subway stopping location.

Assignment now runs in two passes. Station-type objects
(`public_transport=station`, `railway=station|halt`, `amenity=ferry_terminal`,
`aerialway=station`) are assigned first, and only the feed stations left over
fall back to a stop_position or platform. A fallback rather than a filter:
plenty of stations are mapped with no station node at all, and a
stop_position is a better answer there than none. The second pass stays gated
on radius, class and name similarity like any other candidate, so it cannot
reach further than the first, and each pass still assigns greedily by score,
so two adjacent stations each take their own node.

**Consumers who pin station ids**: `Station.OSMID` changes wherever a
stop_position was previously winning, and the adopted station name may change
with it. No drawn geometry moves.

## 0.4.4

### The GTFS stop to OSM object join is published

Shipped in 0.4.4 without notes. A build now writes `<out>/stops.json`
alongside the route index, mapping `<feed-onestop>:<stop_id>` to the OSM
object the matcher chose — `"node/597928315"`. A client holding a feed's own
stop id had no way to reach the OSM object portolan had already identified,
and was left to re-find it by name and coordinates, which cannot tell three
stations called Chambers St apart.

## 0.4.3

### The bundling mate range now reaches the bundler

`split_merge_dist` — the kiss-rule range within which two sustained-parallel
edges are read as one visual corridor — is 16 m, up from 12 m.

It was supposed to move a release ago and did not. The value is written in
three places: a package var in `bundle_edges.go`, the `dial()` default beside
it, and `pipeline.DefaultDials`. The pipeline installs `DefaultDials` before
every run and `dial()` prefers any non-zero tuned value, so `DefaultDials` is
the only one that decides — and it still said 12 while the other two were
moved to 18 and then to 16. Both intermediate values were inert: builds made
with them are byte-identical to 0.4.2, every output file, on both benchmark
networks. All three literals now agree, with a comment at the var block
naming which one wins.

**Consumers who pin pixels**: geometry moves on every network, because a
wider mate range bundles track pairs that were previously drawn as separate
ribbons. Measured on NYC subway — 1,413 drawn features to 1,443 (+2.1%) with
total ink flat at 2,065 km (+0.03%), so this is corridors being restacked
rather than track appearing or vanishing. It also takes a gate off the
`sound` score: the sharpest on-corridor turn drops from 51 degrees to 39,
clearing the jaggedness gate, while alignment to the reference network is
unchanged at sub-metre scale (forward mean 2.4 m to 2.5 m, p90 4.7 m to
4.8 m).

The effect is concentrated where tracks genuinely run 12-16 m apart, which
is why this is a patch rather than a redraw: Chicago CTA over the same
range is 1,060 features before and after, with ink flat to five significant
figures at 2,184 km. Expect movement on dense multi-track trunks and almost
none elsewhere.

### Uploaded saves are their own group in the atlas

Three things the workbench's `.metro` upload was missing once there was more
than one of them in the feed picker: uploaded saves now sort under their own
heading rather than among the 1,499 real agencies, they are named from the
uploaded filename rather than the save header (every Subway Builder save is
called "Current Game", so two uploads listed as two identical rows and the
second silently overwrote the first), and they can be deleted —
`POST /api/import/metro/delete?feed=<key>` removes the config entry and every
file the importer wrote. Deletion is guarded server-side on an explicit
`imported` marker, not the key prefix, so no curated feed can be removed.

The workbench does not ship in the release archives, so this reaches you only
from a repo checkout.

## 0.4.1

### Centerline refinement stops folding

Two rendering failures off one game-authored NYC network — a route
drawing a sine wave through a station, and another drawing 766 km of
scribble across four blocks — were one instability at two amplitudes.
Present since at least 0.3.2; that network is simply the first to hold
the trigger geometry at scale.

A corridor whose two directional tracks sit 5-22 m apart and BREATHE
crosses `StrandGap` and the kiss guards repeatedly, so the median's
vote set never settles. The metro median filter's short window passed
that flap through as a standing wave; where the wave outran the local
turn radius the polyline folded, and a fold compounds — it is in the
base line next iteration, densified into more samples whose normals
flip across it, while `moved` never falls to the convergence break.

- The ±60 m majority window over the offset series now runs for EVERY
  mode. It was street-only, with metro deferred to an all-modes
  centering session; the flap is a breathing-separation phenomenon, not
  a street one.
- `bundle.Refine` refuses any iteration that grows the line by more
  than 2% + 30 m. A lateral centering move conserves arc length, so
  growth is the fold signature: keep the last stable line and stop.

**Consumers who pin pixels**: metro centerlines are smoother through
sections where the track group's separation varies, and a corridor that
was previously drawn folded is now drawn as a line. Measured on the
failing network — turning sum 4,912° → 1,918° at the sine, 26,231° →
201° at the scribble, and drawn-vs-matched-path alignment from 35.3 m
mean (175.6 m worst) to 5.8 m mean (8.5 m worst).

## 0.4.0

### Yards are first-class regions

A downtown looked like a rail atlas instead of a transit map because
storage ladders and shop leads are drawn steel nobody rides. Yards are now
detected as REGIONS and kept out of the bundling pools.

- **Detection** — one OSM parse splits the extract into regular and
  service pools; regions come from parallel-track density, each traced to
  a polygonal outline from its cell mask, with entrances where track
  pierces that outline. Calibration is locked against the NYC fixture.
- **The oracle** — MATCH and SPLIT walk yard steel under penalty and keep
  it out of every pool, the stable-twin guard consults the region oracle,
  and region spine skeletons substitute through yards. A route that
  genuinely through-runs on yard steel still rides; the ladder stops
  bundling.
- **Centerlines** — a Prim-style Steiner forest over the entrance nodes
  picks which steel carries a corridor (a second route reuses the first
  one's trunk by construction), then a perpendicular cross-section centres
  the result on the bundle median. NYC: 1,080 centerlines over 336 km in
  89 of 91 regions. Emitted as `yard_centerline`.
- Yards are drawable in the sketch editor, with the detected result
  underneath, and there is a console debug overlay for region fills,
  skeletons, spines and entrances.

Two centerline rules need no drawn ground truth and are gated on the NYC
fixture: every entrance carries a centerline (98.2%, gate 95%), a
centerline sits on real track (p90 5.6 m, p99 15.4 m), and it does not
kink (p99 11.5°, max 53.9°). The remaining rules await drawn yards to
grade against; the yard IoU ratchet stands at 0.75 against a 0.98 target.

### Geometry change: the corner fillet is gone

`filletCorners` replaced a cluster of turning vertices with a circular arc
tangent to the straightened arms. It was built for genuine 90° street
corners, and to catch those on chord-straightened polylines it triggered
at 9° per joint — but a long sweeping curve, after the same straightening,
is an ~11°-per-joint polyline. It could not tell them apart, and redrew
real curves as straight–arc–straight: the 2/3 at Beekman St ran 6.5 m off
its centerline, the B/D through Chrystie St 10.6 m. Both now sit within
1.7 m.

**Consumers who pin pixels will see two changes**: sweeping curves follow
their steel, and 90° street corners draw faceted again until a fillet
gated on where the bend is CONCENTRATED replaces the one gated on its
total.

### Feeds

- `nyc-ferry` carries its Transitland onestop id, so the feed can be
  fetched rather than silently skipped.
- `toronto`, `ttc-surface`, `paris` and `london` ship with
  `--allow-unmatched`: each has a small set of patterns whose steel the
  extract cannot supply (TTC's 50x streetcar branches, new Paris
  tram-trains, the Bakerloo's shp_1_314). Drawing them with gap chords
  beats leaving four metros off the map.
