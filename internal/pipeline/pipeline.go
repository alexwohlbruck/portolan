// Package pipeline wires the stages end-to-end. RESET 2026-07-13: all
// algorithm stages are stubs (internal/stages); this file keeps the working
// scaffolding — loaders, frame, stage dumps, scorer plumbing, emit format —
// so the workbench and gates run against whatever the stages produce.
// The reimplementation brief is docs/FRESH-START.md.
package pipeline

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexwohlbruck/portolan/internal/bundle"
	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
	"github.com/alexwohlbruck/portolan/internal/mode"
	"github.com/alexwohlbruck/portolan/internal/osm"
	"github.com/alexwohlbruck/portolan/internal/sketch"
	"github.com/alexwohlbruck/portolan/internal/stages"
	"github.com/alexwohlbruck/portolan/internal/style"
	"github.com/alexwohlbruck/portolan/internal/yards"
)

// Dials — tuning parameters surfaced in the atlas UI. Stage authors: add
// dials here (flat json floats, stage-prefixed so the panel groups them)
// and read them via stages.Tuning — they appear in the panel automatically.
type Dials struct {
	JoinTol float64 `json:"join_tol"`
	Cover   float64 `json:"cover"`

	MatchReach      float64 `json:"match_reach"`
	MatchMaxSamples float64 `json:"match_max_samples"`
	MatchCands      float64 `json:"match_cands"`
	MatchWHead      float64 `json:"match_w_head"`
	MatchWTurn      float64 `json:"match_w_turn"`
	MatchBonusRoute float64 `json:"match_bonus_route"`
	MatchBonusColor float64 `json:"match_bonus_color"`
	MatchBonusOther float64 `json:"match_bonus_other"`
	MatchGapCost    float64 `json:"match_gap_cost"`
	MatchGapFree    float64 `json:"match_gap_free"`

	SplitMinRefine   float64 `json:"split_min_refine"`
	SplitMaxRefine   float64 `json:"split_max_refine"`
	SplitMateMax     float64 `json:"split_mate_max"`
	SplitMateRun     float64 `json:"split_mate_run"`
	SplitMergeDist   float64 `json:"split_merge_dist"`
	SplitMergeRun    float64 `json:"split_merge_run"`
	SplitCoMergeDist float64 `json:"split_co_merge_dist"`

	OrderSep float64 `json:"order_sep"`

	// Yard detection (internal/yards). yard_par_reach ≥ 32 pushes the
	// cross-section queries off their capped fast path — correct, slow.
	YardParReach  float64 `json:"yard_par_reach"`
	YardParNear   float64 `json:"yard_par_near"`
	YardHot       float64 `json:"yard_hot"`
	YardMinTagM   float64 `json:"yard_min_tag_m"`
	YardMinMassM  float64 `json:"yard_min_mass_m"`
	YardPeakUntag float64 `json:"yard_peak_untagged"`
	YardPadM      float64 `json:"yard_pad_m"`

	FairCutBase float64 `json:"fair_cut_base"`
	FairGapPx   float64 `json:"fair_gap_px"`
	FairMaxTurn float64 `json:"fair_max_turn"`
	FairFilletR float64 `json:"fair_fillet_r"`
}

func DefaultDials() Dials {
	return Dials{
		JoinTol: 1.0, Cover: 0.99,
		MatchReach: 90, MatchMaxSamples: 20_000, MatchCands: 14, MatchWHead: 35, MatchWTurn: 0.8,
		MatchBonusRoute: 25, MatchBonusColor: 18, MatchBonusOther: 12,
		MatchGapCost: 75, MatchGapFree: 45,
		SplitMinRefine: 40, SplitMaxRefine: 250_000, SplitMateMax: 12, SplitMateRun: 60,
		SplitMergeDist: 16, SplitMergeRun: 60, SplitCoMergeDist: 4,
		OrderSep: 8,
		// Yard dials: calibrated on the NYC fixture — every known yard
		// detected at hot 5 while the 4-track Queens Blvd express corridor
		// peaks at 3 (LESSONS: >4 strands are yards).
		YardParReach: 30, YardParNear: 12, YardHot: 5,
		YardMinTagM: 500, YardMinMassM: 2000, YardPeakUntag: 8,
		// YardPadM: the outline stands this far off the outermost track —
		// the owner's "a couple of metres of padding". TestNYCYards holds
		// the ring's p50 distance to its own steel to it.
		YardPadM: 6,
		// FairGapPx 4: slot pitch. The ribbon line is 3 px at z15 (metro
		// weight 1.0), so pitch 4 draws a 1 px visible gap between mates
		// — the owner's Apple-tight bundle read (was 6 = a 3 px gap).
		FairCutBase: 60, FairGapPx: 4, FairMaxTurn: 30, FairFilletR: 30,
	}
}

func (d Dials) yardParams() yards.Params {
	return yards.Params{
		ParReach: d.YardParReach, ParNear: d.YardParNear, Hot: d.YardHot,
		MinTagM: d.YardMinTagM, MinMassM: d.YardMinMassM, PeakUntag: d.YardPeakUntag,
		PadM: d.YardPadM,
	}
}

// tuning flattens the dials for the stages (json tags become tuning keys).
func (d Dials) tuning() stages.Tuning {
	raw, _ := json.Marshal(d)
	t := stages.Tuning{}
	json.Unmarshal(raw, &t)
	return t
}

// levelClass maps OSM structure tags to a coarse vertical class. Bridges
// and viaducts flatten onto tunnels in plan view; a stacked el-over-subway
// pair is NOT one corridor, and the merge rules need to know.
func levelClass(tags map[string]string) int {
	if v := tags["bridge"]; v != "" && v != "no" {
		return 1
	}
	if v := tags["tunnel"]; v != "" && v != "no" {
		return -1
	}
	if v := tags["layer"]; v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			switch {
			case n > 0:
				return 1
			case n < 0:
				return -1
			}
		}
	}
	return 0
}

type ChartOpts struct {
	GTFS string
	// GTFSInline: the feed held in memory instead of on disk — table
	// name to CSV text. For an interactive caller whose route and stop
	// tables ARE live editor state, writing a zip per rebuild is a
	// filesystem round trip bought for nothing. Takes precedence over
	// GTFS when set; overlay feeds are a path-only feature.
	GTFSInline gtfs.Tables
	Rail       string
	// Corridors: an AUTHORED corridor graph (GeoJSON), the alternative
	// to Rail and mutually exclusive with it. Setting it skips the whole
	// inference half of the pipeline — internal/osm, internal/bundle,
	// MATCH, SPLIT — because the caller has already stated what those
	// stages exist to work out. See docs/CORRIDORS.md; "-" reads stdin.
	Corridors string
	// CorridorNodes: the nodes half of the graph, when it arrives as the
	// two FeatureCollections writeNetwork emits rather than as one mixed
	// collection. Optional either way.
	CorridorNodes string
	// Anchor: the projection origin, pinned. Unset means derived — from
	// the OSM extent on the Rail path (unchanged), and from a quantized
	// graph extent on the Corridors path (see frameFor). Pin it when a
	// growing network must keep byte-identical geometry as it grows.
	Anchor *geo.LL
	// Streets: optional street extract (osm.LoadStreets). Bus patterns are
	// drawn only when set; the streets join the MATCH graph but never the
	// strand pool.
	Streets string
	// Stops: optional OSM transit-stop extract (tools/city.sh stops).
	// When present, drawn stations are matched against it for their OSM
	// id and — unless style osm_stop_names is off — their name.
	Stops string
	// LineAgencies: regional agencies whose routes keep per-line identity
	// instead of collapsing into one agency trunk (Paris RER A–E). Config
	// curation — see mode.SetLineAgencies.
	LineAgencies []string
	// BBox [w,s,e,n]: clip pattern shapes to the city window. A national
	// feed's Amtrak shape would otherwise leave the extract and draw a
	// gap chord across the continent.
	BBox []float64
	// Exclude: [w,s,e,n] windows to cut pattern shapes OUT of — the
	// territory of GROUP builds that draw this feed themselves. The cut
	// uses the same margin as the clip, so the two builds meet at one
	// line and the world draws the railroad exactly once.
	Exclude [][]float64
	// Style: class defaults and color overrides, already merged
	// global-then-city. Nil means the shipped defaults.
	Style *style.Set
	Out   string
	// Format: "geojson" (default) or "bin" — the flat typed-array form
	// in binary.go, for clients that rebuild interactively and cannot
	// afford to parse 11 MB of text per rebuild.
	Format string
	// Band: emit only the segments visible in one zoom band instead of
	// the union of all four. A POINTER because 0 is itself one of
	// FAIR's bands (15/14/13/0) — an int zero value would silently cut
	// every existing caller down to band 0. Nil is the union.
	Band *int
	// Progress, when set, is called at each stage boundary with the
	// stage's name and a monotonic 0-100. Per-stage granularity is all a
	// supervising client can use — sub-stage percentages would be
	// invented numbers.
	Progress func(stage string, pct int)
	Dials    *Dials
	// Scenario: build the layout for one service scenario (gtfs.Scenario
	// ID) instead of the all-service union — the patterns are restricted
	// to that scenario's set and everything downstream lays out only what
	// actually runs then.
	Scenario string
	// AllowUnmatched: accept rail patterns whose matched walk is mostly
	// GAP. By default that FAILS the build: a rail route that did not
	// path-match is drawn from its shape chords — geometry the map has no
	// business presenting as track — and the correct response is to fix
	// the extract, not to ship the chord. The escape hatch exists for
	// extracts known to be incomplete mid-migration.
	AllowUnmatched bool
	// MaxOffShape: fail the build when more than this percentage of
	// matched arc rides off its own shape (stages.ShapeFidelity). 0 = no
	// bar: only a feed whose shapes are traced on the track can hold one.
	MaxOffShape float64
	// Onestop: transitland onestop id per source GTFS zip, keyed by the
	// zip's basename without ".zip" ("mta-subway" for data/gtfs/
	// mta-subway.zip). Optional; feeds absent here simply contribute no
	// gtfs_ids entries. The chart CLI fills it from --onestop; sync
	// (phase 3) fills it from the registry's onestop fields.
	Onestop map[string]string
	// PeerGTFS: comma list of neighbouring operators' feeds. Only their
	// stops.txt is read, as a second opinion on where a shared stop
	// stands (busstops.go); nothing of theirs is drawn or exported.
	PeerGTFS string
	// ExportGTFS: a directory to write ADJUSTED copies of the source
	// feeds into — each input zip again, with shapes.txt geometry
	// replaced by the matched track walk (export.go). Path-only like
	// overlay feeds, and only on the Rail path: corridors builds have no
	// MATCH stage to take geometry from.
	ExportGTFS string
}

// Chart: CHART (load, proven) → MATCH → SPLIT → ORDER → FAIR → EMIT.
func Chart(o ChartOpts, logf func(string, ...any)) error {
	return ChartCtx(context.Background(), o, logf)
}

// ChartCtx is Chart, abandonable. An interactive caller supersedes
// builds continuously — the client edits a corridor and the build in
// flight is already stale — so a build that cannot be killed piles up
// behind the one that is actually wanted.
func ChartCtx(ctx context.Context, o ChartOpts, logf func(string, ...any)) error {
	d := DefaultDials()
	if o.Dials != nil {
		d = *o.Dials
	}
	stages.SetTuning(d.tuning())
	style.Set_(o.Style)
	if o.Corridors != "" {
		if o.Rail != "" {
			return fmt.Errorf("--rail and --corridors are alternatives: " +
				"either portolan infers the corridor graph or the caller supplies it")
		}
		return chartCorridors(ctx, o, d, logf)
	}
	t0 := time.Now()

	// Async background I/O for debug sidecars (yards, strands, paths, network):
	// overlapped with downstream compute and joined before ChartCtx returns.
	var (
		ioWG  sync.WaitGroup
		ioMu  sync.Mutex
		ioErr error
	)
	defer ioWG.Wait()
	bgIO := func(fn func() error) {
		ioWG.Add(1)
		go func() {
			defer ioWG.Done()
			if err := fn(); err != nil {
				ioMu.Lock()
				if ioErr == nil {
					ioErr = err
				}
				ioMu.Unlock()
			}
		}()
	}
	waitIO := func() error {
		ioWG.Wait()
		return ioErr
	}

	// Launch GTFS load + ServiceInfo concurrently with OSM loading and yards.Build.
	var (
		feedWG    sync.WaitGroup
		feed      *gtfs.Feed
		feedErr   error
		rail      []gtfs.Pattern
		siWG      sync.WaitGroup
		siMemo    *gtfs.ServiceInfo
		siMemoErr error
		drawable  func(gtfs.Route) bool
	)
	if o.GTFS != "" {
		loadCover := d.Cover
		if o.Scenario != "" {
			loadCover = 1.01 // scenario selection replaces union pruning
		}
		drawable = func(r gtfs.Route) bool {
			c := mode.Of(r.Type)
			if c.Hidden() {
				return false
			}
			if c == mode.Bus {
				return o.Streets != ""
			}
			return c.Drawable()
		}
		load := func(r gtfs.Route) bool {
			return drawable(r) || o.Stops != "" && mode.Of(r.Type) == mode.Bus
		}
		feedWG.Add(1)
		go func() {
			defer feedWG.Done()
			feed, feedErr = loadFeeds(o, o.GTFS, loadCover, load)
		}()
		siWG.Add(1)
		go func() {
			defer siWG.Done()
			siMemo, siMemoErr = LoadServiceInfo(o.GTFS)
		}()
	}

	ways, svcWays, err := osm.LoadWithService(o.Rail)
	if err != nil {
		feedWG.Wait()
		siWG.Wait()
		return err
	}
	// Streets load up front because a bus-only operator has no rail at all:
	// its extract is legitimately empty, and bailing on that made every
	// bus-only agency unbuildable — 192 of them in a US-wide run.
	var sways []osm.Way
	if o.Streets != "" {
		if sways, err = osm.LoadStreets(o.Streets); err != nil {
			feedWG.Wait()
			siWG.Wait()
			return err
		}
	}
	// With only stops, a bus-only feed still names its signs; the window
	// stands in for the pools it would otherwise be centered on.
	stopsOnly := len(ways) == 0 && len(sways) == 0
	if stopsOnly && (o.Stops == "" || len(o.BBox) != 4) {
		feedWG.Wait()
		siWG.Wait()
		return fmt.Errorf("no regular-service rail ways in %s and no street extract", o.Rail)
	}
	// The projection center comes from the REGULAR pool only — service
	// ways joining FrameOf would shift every emitted coordinate in every
	// existing build by rounding. Streets are held out for that same
	// reason, so every feed that HAS rail keeps byte-identical geometry.
	// A bus-only feed has no rail pool to center on, so there — and only
	// there — the frame falls back to the streets.
	frameWays := ways
	if len(frameWays) == 0 {
		frameWays = sways
	}
	frame := FrameOf(frameWays)
	if stopsOnly {
		frame = geo.NewFrame(geo.LL{Lon: (o.BBox[0] + o.BBox[2]) / 2, Lat: (o.BBox[1] + o.BBox[3]) / 2})
	}
	if o.GTFS != "" {
		feedWG.Wait()
		if feedErr != nil {
			siWG.Wait()
			return feedErr
		}
		for _, pat := range feed.Patterns {
			if drawable(pat.Route) {
				rail = append(rail, pat)
			}
		}
		logf("chart: %d drawable patterns of %d total", len(rail), len(feed.Patterns))
		// Nothing to draw (an intercity bus feed with no street layer) means
		// nothing can match: skip the yards and strands of a national extract.
		if len(rail) == 0 {
			ways, svcWays, sways = nil, nil, nil
		}
	}
	if len(o.BBox) == 4 {
		ways = windowWays(ways, o.BBox)
		svcWays = windowWays(svcWays, o.BBox)
		sways = windowWays(sways, o.BBox)
	}
	xover := map[string]bool{}
	for _, w := range ways {
		if w.Tags["service"] == "crossover" {
			xover[w.ID] = true
		}
	}
	stages.SetCrossoverWays(xover)
	toTracks := func(ws []osm.Way) []bundle.Track {
		ts := make([]bundle.Track, len(ws))
		for i, w := range ws {
			pts := make([]geo.Pt, len(w.Coords))
			for j, ll := range w.Coords {
				pts[j] = frame.ToXY(ll)
			}
			ts[i] = bundle.Track{ID: w.ID, Line: geo.NewLine(pts),
				Level: levelClass(w.Tags)}
		}
		return ts
	}
	tracks := toTracks(ways)
	{
		cls := make(map[string]string, len(ways))
		for _, w := range ways {
			cls[w.ID] = w.Tags["railway"]
		}
		tracks = stages.WeldSeaways(tracks, cls)
	}
	// streets are a separate opt-in layer for bus matching: they join the
	// class/level maps and the MATCH graph, but never the strand pool —
	// a street way IS the drawn road centerline already, and 100k street
	// lines through bundling would be pure cost.
	var streetTracks []bundle.Track
	if len(sways) > 0 {
		streetTracks = toTracks(sways)
		ways = append(ways, sways...)
	}
	// Yard regions: service steel plus the regular pool feed the detector;
	// neither the strand pool nor the frame ever see service ways. The
	// service tracks DO join the match graph below (under penalty) so
	// genuine through-running on yard steel can ride — and therefore the
	// class and level maps must know them too, or classCompat sees ""
	// (always compatible) and a yard tunnel reads as surface.
	var yix *yards.Index
	var svcTracks []bundle.Track
	if style.Active().Yards {
		ty := time.Now()
		svcTracks = toTracks(svcWays)
		yt := make([]yards.Track, 0, len(tracks)+len(svcTracks))
		for i := range tracks {
			yt = append(yt, yards.Track{ID: tracks[i].ID, Line: tracks[i].Line,
				Service: ways[i].Tags["service"], Level: tracks[i].Level})
		}
		for i, st := range svcTracks {
			yt = append(yt, yards.Track{ID: st.ID, Line: st.Line,
				Service: svcWays[i].Tags["service"], Level: st.Level})
		}
		yix = yards.Build(yt, d.yardParams())
		steel := 0.0
		for _, r := range yix.Regions() {
			steel += r.TrackLen
		}
		logf("chart: %d yard regions, %.0f km yard steel (%.1fs)",
			len(yix.Regions()), steel/1000, time.Since(ty).Seconds())
	}
	noDebug := os.Getenv("PORTOLAN_NO_DEBUG") != ""
	stages.SetYards(yix)
	if !noDebug {
		bgIO(func() error { return writeYards(o.Out+".yards.geojson", yix, frame) })
	}
	lvls := map[string]int{}
	for _, t := range tracks {
		if t.Level != 0 {
			lvls[t.ID] = t.Level
		}
	}
	for _, t := range streetTracks {
		if t.Level != 0 {
			lvls[t.ID] = t.Level
		}
	}
	for _, t := range svcTracks {
		if t.Level != 0 {
			lvls[t.ID] = t.Level
		}
	}
	stages.SetWayLevels(lvls)
	cls := map[string]string{}
	for _, w := range ways {
		cls[w.ID] = w.Tags["railway"]
	}
	for _, w := range svcWays {
		cls[w.ID] = w.Tags["railway"]
	}
	stages.SetWayRailClass(cls)
	if o.GTFS == "" {
		strands := bundle.Chain(tracks, d.JoinTol)
		logf("chart: %d rail ways (+%d street) → %d strands (%.1fs)",
			len(tracks), len(streetTracks), len(strands), time.Since(t0).Seconds())
		if err := writeStrands(o.Out+".strands.geojson", strands, frame); err != nil {
			_ = waitIO()
			return err
		}
		if err := waitIO(); err != nil {
			return err
		}
		logf("chart: no GTFS — strands dump only")
		return nil
	}
	// Strands dump is a debug sidecar when GTFS is present: run concurrently
	// with MATCH/SPLIT instead of blocking the critical path (skipped when
	// PORTOLAN_NO_DEBUG=1 for headless global sync builds).
	if !noDebug {
		strandsTracks := tracks
		bgIO(func() error {
			strands := bundle.Chain(strandsTracks, d.JoinTol)
			return writeStrands(o.Out+".strands.geojson", strands, frame)
		})
	}
	serviceInfo := func() (*gtfs.ServiceInfo, error) {
		siWG.Wait()
		return siMemo, siMemoErr
	}
	// scenario selection runs BEFORE the bbox clip: clipping rewrites a
	// pattern's ShapeID to "<shape>#clipN", and a scenario names patterns
	// by (route, shape) — filtering after the clip silently dropped every
	// pattern that touched the window edge.
	if o.Scenario != "" {
		si, err := serviceInfo()
		if err != nil {
			return fmt.Errorf("scenario build: %w", err)
		}
		var sc *gtfs.Scenario
		for _, s := range gtfs.BuildScenarios(si, d.Cover) {
			if s.ID == o.Scenario {
				sc = &s
				break
			}
		}
		if sc == nil {
			return fmt.Errorf("unknown scenario %q", o.Scenario)
		}
		// Select, not sc.Keys: the scenario is DERIVED from rail ink but
		// DRAWS everything that runs in its hours (buses, ferries, the
		// commuter railroads).
		draw := si.Select(sc.Cells, d.Cover)
		var keep []gtfs.Pattern
		for _, pat := range rail {
			if draw[gtfs.PatKey{Route: pat.Route.ID, Shape: pat.ShapeID}] {
				keep = append(keep, pat)
			}
		}
		before := len(rail)
		rail = keep
		logf("scenario %s (%s): %d of %d patterns run", sc.ID, sc.Label, len(rail), before)
		if len(rail) == 0 {
			return fmt.Errorf("scenario %s has no patterns", sc.ID)
		}
	}
	if len(o.BBox) == 4 {
		before := len(rail)
		rail = clipPatterns(rail, o.BBox)
		logf("chart: bbox clip: %d patterns → %d in-window pieces", before, len(rail))
		if bare := marginWithoutTrack(rail, o.BBox, tracks, frame); bare >= 5 {
			logf("WARNING chart: %.0f pattern-km in the window margin have no track under them — the rail extract stops short of the ~2 km the shapes are kept for, and those stretches will be bridged, not matched (refetch: tools/feed.sh rail)", bare)
		}
	}
	if len(o.Exclude) > 0 {
		before := len(rail)
		rail = excludePatterns(rail, o.Exclude)
		logf("chart: %d exclude window(s): %d patterns → %d pieces outside", len(o.Exclude), before, len(rail))
	}

	if v := os.Getenv("PORTOLAN_DBG3"); v != "" {
		var la, lo float64
		fmt.Sscanf(v, "%f,%f", &la, &lo)
		stages.SetDbg3(frame.ToXY(geo.LL{Lat: la, Lon: lo}))
	}
	stages.SetFerryRoutes(routeSetOf(feed.Routes, mode.Ferry))
	stopLL := make(map[string]geo.LL, len(feed.Stops))
	for id, s := range feed.Stops {
		stopLL[id] = s.LL
	}
	stages.SetStopCoords(stopLL)
	// per-pattern activity masks power dynamic time rendering AND per-
	// segment service (docs/DYNAMIC-SERVICE.md): SPLIT ORs them onto the
	// edges each pattern rides, so a short-turned route's tail carries
	// only the full-length pattern's hours. Best-effort — a feed without
	// a usable calendar builds a map without acts and the viewer falls
	// back to route-level masks.
	var patActs map[string]gtfs.Mask168
	if si, err := serviceInfo(); err == nil {
		pm := si.PatternMasks()
		patActs = make(map[string]gtfs.Mask168, len(pm))
		for k, m := range pm {
			patActs[k.Route+"\x1f"+k.Shape] = m
		}
		stages.SetPatternActs(patActs)
		logf("chart: activity masks for %d patterns", len(pm))
	} else {
		stages.SetPatternActs(nil)
		logf("chart: no activity masks (%v) — time filtering will be route-level", err)
	}
	la := map[string]bool{}
	for _, a := range o.LineAgencies {
		la[strings.TrimSpace(a)] = true
	}
	mode.SetLineAgencies(la)
	stages.SetAgencyNames(feed.Agencies)
	mode.SetAgencyNames(feed.Agencies)
	// Rail first, then streets, then service steel: appending keeps every
	// rail piece id identical to a build without the extra layers.
	matchTracks := tracks
	if len(streetTracks) > 0 || len(svcTracks) > 0 {
		matchTracks = append(append(append([]bundle.Track{},
			tracks...), streetTracks...), svcTracks...)
	}
	paths, err := stages.Match(rail, matchTracks, frame)
	if err != nil {
		return fmt.Errorf("MATCH: %w", err)
	}
	logf("match: %d patterns → %d paths (%.1fs)",
		len(rail), len(paths), time.Since(t0).Seconds())
	// A TRAM cannot leave its rails. A streetcar pattern that fails the
	// match gate while the same route has patterns that pass it is not a
	// hole in the extract — the rails are demonstrably there — it is the
	// agency publishing a diversion or a replacement bus under the
	// streetcar's route id: Toronto files the 507's shuttle along Lake
	// Shore, 98% of it on streets with no track, as a 507. Drawn, it is a
	// tram line where no tram can run. Those patterns are left off the
	// map, and their kerbside stops with them (the stations stage reads
	// the patterns); the route stays on it by the ones that ride track. A
	// route with NO passing pattern is kept and judged by the gate below
	// as before — that one may really be an unmapped line.
	{
		//
		// The same goes, for any rail mode, for the RARE variant: a
		// pattern carrying under a tenth of its route's trips that fails
		// while the rest pass is a depot run or a one-off diversion (the
		// Elizabeth line's fifteen daily moves into Ilford depot), and a
		// chord through a yard is not worth drawing as a railway.
		rides, trips := map[string]bool{}, map[string]int{}
		for _, p := range paths {
			trips[p.Pattern.Route.ID] += p.Pattern.Trips
			if _, _, bad := unmatchedGap(p); !bad {
				rides[p.Pattern.Route.ID] = true
			}
		}
		dropped := map[[2]string]bool{}
		kept := paths[:0:0]
		for _, p := range paths {
			md := mode.Of(p.Pattern.Route.Type)
			if _, _, bad := unmatchedGap(p); bad && rides[p.Pattern.Route.ID] && md.Trunked() && md != mode.Ferry &&
				(md == mode.Tram || 10*p.Pattern.Trips < trips[p.Pattern.Route.ID]) {
				dropped[[2]string{p.Pattern.Route.ID, p.Pattern.ShapeID}] = true
				continue
			}
			kept = append(kept, p)
		}
		if len(dropped) > 0 {
			logf("match: %d pattern(s) run mostly off the rails their route has (diversion, replacement bus or depot run) — not drawn", len(dropped))
			paths = kept
			pats := rail[:0:0]
			for _, pt := range rail {
				if !dropped[[2]string{pt.Route.ID, pt.ShapeID}] {
					pats = append(pats, pt)
				}
			}
			rail = pats
		}
	}
	stages.TidyBusPaths(paths, frame)
	fid := stages.ShapeFidelity(paths, frame)
	logf("match: %.1f of %.0f pattern-km ride more than %.0f m off their own shape (%.2f%%), %.1f km bridged",
		fid.Off/1000, fid.Total/1000, stages.OffShape, fid.Pct(), fid.Bridged/1000)
	if len(fid.Worst) > 0 {
		logf("match: furthest off shape: %s", strings.Join(fid.Worst, "; "))
	}
	if o.MaxOffShape > 0 && fid.Pct() > o.MaxOffShape {
		return fmt.Errorf("MATCH: %.2f%% of matched arc is off its own shape, over the %.2f%% bar (--max-off-shape); worst: %s",
			fid.Pct(), o.MaxOffShape, strings.Join(fid.Worst, "; "))
	}
	if !noDebug {
		pathsSnap := append([]stages.Path(nil), paths...)
		bgIO(func() error { return writePaths(o.Out+".paths.geojson", pathsSnap, frame) })
	}
	if o.ExportGTFS != "" && o.GTFS != "" {
		if err := exportGTFS(o.ExportGTFS, o.GTFS, paths, frame, style.Active(), logf); err != nil {
			return fmt.Errorf("EXPORT: %w", err)
		}
	}
	// MATCH, the paths dump and the export were the last readers of the
	// source shape polylines and of the per-step way tokens: everything
	// downstream reads a path's Line, Steps and pattern metadata (route,
	// ids, terminals). Dropping the references here releases every input
	// shape — the largest retained input on a metro build — for the rest
	// of it.
	var busSides, tramSides map[string]stopSide
	if o.Stops != "" {
		busSides = stopSides(feed.Patterns, mode.Bus, false, feed.Stops, frame)
		tramSides = stopSides(feed.Patterns, mode.Tram, true, feed.Stops, frame)
	}
	for i := range paths {
		paths[i].Pattern.Shape = nil
		paths[i].WayIDs = nil
	}
	for i := range rail {
		rail[i].Shape = nil
	}
	for i := range feed.Patterns {
		feed.Patterns[i].Shape = nil
	}
	// PORTOLAN_MATCH_ONLY=1: stop after MATCH + the paths dump. Debug
	// family (PORTOLAN_DBG*): iterating on a match diagnosis pays SPLIT's
	// minutes on every loop otherwise.
	if os.Getenv("PORTOLAN_MATCH_ONLY") != "" {
		logf("match-only: stopping before SPLIT (PORTOLAN_MATCH_ONLY)")
		return nil
	}
	// classes with trunk policy "none" stop here: their matched path IS the
	// deliverable (a street centerline walk), so they skip SPLIT/ORDER/FAIR
	// entirely and emit directly — path matching and nothing more. Buses by
	// default; config can move any class either way.
	var busPaths, railPaths []stages.Path
	for _, p := range paths {
		if mode.Of(p.Pattern.Route.Type).Trunked() {
			railPaths = append(railPaths, p)
		} else {
			busPaths = append(busPaths, p)
		}
	}
	// THE MATCH GATE: every rail-class pattern must actually ride track.
	// A mostly-GAP walk means the drawn line is the shape's chords wearing
	// a track costume — invalid output, not a style choice. Ferries are
	// exempt (harbor lanes are legitimately unmapped water). Threshold:
	// a quarter of the route AND a real distance, so an OSM pothole under
	// one station throat does not fail a city.
	{
		var bad []string
		for _, p := range railPaths {
			if mode.Of(p.Pattern.Route.Type) == mode.Ferry {
				continue
			}
			if gap, tot, isBad := unmatchedGap(p); isBad {
				bad = append(bad, fmt.Sprintf("%s/%s (%.0f%% gap, %.0f km)",
					p.Pattern.Route.ID, p.Pattern.ShapeID, 100*gap/tot, gap/1000))
			}
		}
		if len(bad) > 0 {
			msg := fmt.Sprintf("MATCH: %d rail pattern(s) failed to path-match: %s",
				len(bad), strings.Join(bad, "; "))
			if !o.AllowUnmatched {
				return fmt.Errorf("%s — fix the rail extract (or --allow-unmatched to ship anyway)", msg)
			}
			logf("WARNING %s (--allow-unmatched)", msg)
		}
	}
	// SPLIT must see the SAME track slice as MATCH: path steps index into
	// the match graph's pieces, and buildTrackGraphCached only returns that
	// graph for the identical slice. (A rail+used-streets subset here
	// panicked on piece ids past the smaller graph's range.)
	net, err := stages.Split(railPaths, matchTracks)
	if err != nil {
		return fmt.Errorf("SPLIT: %w", err)
	}
	logf("split: %d nodes, %d edges (%.1fs)",
		len(net.Nodes), len(net.Edges), time.Since(t0).Seconds())
	bgIO(func() error { return writeNetwork(o.Out, net, frame) })
	if err := layout(layoutIn{
		ctx: ctx, o: o, d: d, frame: frame, t0: t0,
		net: net, feed: feed, rail: railPaths, bus: busPaths,
		pats: rail, acts: patActs, tracks: matchTracks, busSides: busSides, tramSides: tramSides,
	}, logf); err != nil {
		_ = waitIO()
		return err
	}
	return waitIO()
}

// layoutIn is everything the drawing half of the pipeline needs, once
// the corridor graph exists. The two geometry sources — inferred from
// OSM, or handed over by the caller — meet here and share every stage
// from ORDER on, so neither can drift from the other.
type layoutIn struct {
	ctx   context.Context
	o     ChartOpts
	d     Dials
	frame geo.Frame
	t0    time.Time
	net   *stages.Network
	feed  *gtfs.Feed
	// rail: the walks FAIR attests junction movements from, and the
	// terminal-cut pass reads pattern terminals from. May be empty on
	// an authored graph whose routes need no attestation.
	rail []stages.Path
	// bus: classes with trunk policy "none" — their matched path IS the
	// deliverable, emitted directly. Never populated on a corridor graph:
	// there is no street matching to do when the corridors are given.
	bus []stages.Path
	// pats: the patterns the stations stage groups stops from.
	pats []gtfs.Pattern
	acts map[string]gtfs.Mask168
	// tracks: the slice MATCH and SPLIT ran on, which path steps index
	// into. Nil on a corridor graph: there are no OSM ways to attribute.
	tracks []bundle.Track
	// busSides: which side of the street each bus stop is on, read off
	// the source shapes before they were released.
	busSides map[string]stopSide
	// tramSides: the same for tram stops, to find the platform on their
	// own track.
	tramSides map[string]stopSide
}

// layout: ORDER → FAIR → terminal cuts → stations → caterpillars → emit.
func layout(in layoutIn, logf func(string, ...any)) error {
	o, d, frame, t0 := in.o, in.d, in.frame, in.t0
	net, feed := in.net, in.feed
	ctx := in.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	step := func(stage string, pct int) {
		if o.Progress != nil {
			o.Progress(stage, pct)
		}
	}

	step("order", 55)
	slots, err := stages.OrderCtx(ctx, net, feed.Routes)
	if err != nil {
		return fmt.Errorf("ORDER: %w", err)
	}
	logf("order: slots on %d edges (%.1fs)", len(slots), time.Since(t0).Seconds())
	step("fair", 65)
	segs, err := stages.FairCtx(ctx, net, slots, feed.Routes, in.rail)
	if err != nil {
		return fmt.Errorf("FAIR: %w", err)
	}
	logf("fair: %d segments (%.1fs)", len(segs), time.Since(t0).Seconds())
	// terminal cuts: per-piece activity at short-turn terminals, so the
	// M's weekend map ends at Essex St and its night map at Myrtle Av —
	// geometry-only post-pass, no ORDER/FAIR decisions change. A feed
	// with no calendar has no pattern masks, and the pass returns the
	// segments untouched — there are no hours to cut at.
	nb := len(segs)
	terms := make([][2]geo.Pt, len(in.rail))
	for i := range in.rail {
		pat := in.rail[i].Pattern
		if pat.TermA != (geo.LL{}) {
			terms[i][0] = frame.ToXY(pat.TermA)
		}
		if pat.TermB != (geo.LL{}) {
			terms[i][1] = frame.ToXY(pat.TermB)
		}
	}
	segs = stages.CutSegmentsAtTerminals(segs, in.rail, terms, frame, o.BBox)
	logf("terminal cuts: %d segments → %d (%.1fs)", nb, len(segs), time.Since(t0).Seconds())
	if len(o.BBox) == 4 || len(o.Exclude) > 0 {
		nb = len(segs)
		var before float64
		for _, sg := range segs {
			before += sg.Line.Len()
		}
		segs = trimToWindows(segs, frame, o.BBox, o.Exclude)
		var after float64
		for _, sg := range segs {
			after += sg.Line.Len()
		}
		logf("window trim: %d segments → %d, %.1f km of overshoot cut",
			nb, len(segs), (before-after)/1000)
	}
	if len(in.bus) > 0 {
		bsegs := stages.DirectSegments(in.bus)
		logf("direct: %d paths → %d deduped segments", len(in.bus), len(bsegs))
		segs = append(segs, bsegs...)
	}
	// STATIONS: platforms → merged, classed, ranked stations, snapped
	// onto the drawn ribbons (docs/STOP-LABELS.md). Built from the same
	// pattern list that drew the map, so a scenario build's stations are
	// that scenario's too.
	step("stations", 80)
	sts := BuildStations(feed, in.pats, o.BBox, in.acts)
	SnapStations(sts, segs, frame, d.FairGapPx, feed.Routes, o.BBox)
	nm := 0
	for i := range sts {
		nm += len(sts[i].Markers)
	}
	logf("stations: %d (%d markers) from %d patterns", len(sts), nm, len(in.pats))
	// OSM stop matching: give each station its OSM object id, and adopt
	// the name on the sign over the feed's bookkeeping. Entirely opt-in —
	// a city with no stops extract loads nothing and matches nothing.
	var busStops []Station
	var poles map[string]geo.LL
	if o.Stops != "" {
		ostops, err := LoadOSMStops(o.Stops)
		if err != nil {
			return err
		}
		if len(ostops) == 0 {
			// the file is configured, so an empty load is a missing extract
			// on this host, not an opted-out city
			logf("WARNING osm stops: %s is missing or empty — stations ship without OSM ids", o.Stops)
		} else {
			ms := MatchOSMStops(sts, ostops, frame)
			renamed := ApplyOSMStopMatches(sts, ms, style.Active().OSMStopNames)
			logf("osm stops: %d/%d stations matched of %d osm stops, %d renamed",
				len(ms), len(sts), len(ostops), renamed)
			// buses draw no stations but their stops still have a sign
			busStops = BuildBusStops(feed, feed.Patterns, o.BBox)
			if len(busStops) > 0 {
				bm := withSiblings(busStops, MatchOSMStops(busStops, ostops, frame))
				br := ApplyOSMStopMatches(busStops, bm, style.Active().OSMStopNames)
				poles = polePositions(busStops, ostops, func(id string) gtfs.Stop { return feed.Stops[id] },
					in.busSides, frame, loadPeerStops(o.PeerGTFS, o.BBox, logf))
				logf("osm stops: %d/%d bus stops matched, %d renamed, %d placed on their pole",
					len(bm), len(busStops), br, len(poles))
			}
			plats, err := LoadOSMPlatforms(o.Stops)
			if err != nil {
				return err
			}
			onPlatform := platformPositions(feed.Stops, plats, in.tramSides, frame)
			if len(onPlatform) > 0 {
				if poles == nil {
					poles = map[string]geo.LL{}
				}
				for id, ll := range onPlatform {
					poles[id] = ll
				}
				logf("osm stops: %d tram stops moved onto their platform of %d mapped", len(onPlatform), len(plats))
			}
		}
	}
	// caterpillars: inline route bullets riding the ribbons, anchored on
	// straight mid-station stretches (fork symbol-anchor-offset does the
	// pixel-space group placement client-side). Style knob, global or
	// per-city: style caterpillars=false builds a map without them.
	step("caterpillars", 90)
	var cats []CatBullet
	if style.Active().Caterpillars {
		cats = BuildCaterpillars(segs, sts, feed.Routes, frame)
		logf("caterpillars: %d bullets in %d chains", len(cats), func() int {
			g := map[int]bool{}
			for _, c := range cats {
				g[c.Group] = true
			}
			return len(g)
		}())
	} else {
		logf("caterpillars: off (style)")
	}
	if err := writeStations(o.Out+".stations.geojson", sts, cats,
		onestopByPrefix(o.GTFS, o.Onestop)); err != nil {
		return err
	}
	// the corrected export says what the map says: stops.txt carries each
	// stop's OSM name, and each matched bus stop stands on its OSM pole, so
	// the planner sends riders to the sign
	if o.ExportGTFS != "" && o.GTFS != "" {
		n, err := fixExportStops(o.ExportGTFS, o.GTFS, stopFixes(signNames(sts, busStops), poles))
		if err != nil {
			return fmt.Errorf("EXPORT stops: %w", err)
		}
		logf("export: %d stops renamed or moved from OSM", n)
	}
	// the resolved style travels WITH the build: the viewer renders widths,
	// opacities and floors from this manifest instead of duplicating the
	// table in JavaScript, so config edits land without touching the UI.
	if raw, err := style.Active().MarshalManifest(); err == nil {
		if err := os.WriteFile(o.Out+".style.json", raw, 0o644); err != nil {
			return err
		}
	}
	step("emit", 95)
	stages.AttributeWays(segs, append(append([]stages.Path{}, in.rail...), in.bus...), in.tracks)
	if err := writeSegments(o, segs, frame, logf); err != nil {
		return err
	}
	step("done", 100)
	return nil
}

// writeSegments emits the ribbons in the requested form. Band filtering
// happens here, after every stage has seen the whole network: ORDER and
// FAIR need all four bands to decide slots and junction drawing, and
// dropping three of them earlier would change the map rather than just
// the download.
func writeSegments(o ChartOpts, segs []stages.Segment, frame geo.Frame,
	logf func(string, ...any)) error {

	band := BandUnion
	if o.Band != nil {
		band = *o.Band
		before := len(segs)
		segs = FilterBand(segs, band)
		logf("emit: band %d — %d of %d segments", band, len(segs), before)
	}
	switch o.Format {
	case "", "geojson":
		return WriteSegmentsGeoJSON(o.Out, segs, frame)
	case "bin":
		return WriteSegmentsBinary(o.Out, segs, frame, band)
	}
	return fmt.Errorf("--format %q: want geojson or bin", o.Format)
}

type SoundOpts struct {
	Network string
	Build   string
}

func Sound(o SoundOpts) (*sketch.Result, error) {
	net, err := sketch.LoadNetwork(o.Network)
	if err != nil {
		return nil, err
	}
	if len(net.Lines) == 0 {
		return nil, fmt.Errorf("network is empty")
	}
	frame, _ := net.Frame()
	feats, err := LoadBuildFeatures(o.Build, frame)
	if err != nil {
		return nil, err
	}
	res := sketch.Score(net, feats, frame)
	// Drawn yards grade the yard detector against the same document, out
	// of the sidecar the build already writes. A drawing with no yards
	// costs nothing and reports nothing.
	if len(net.Yards) > 0 {
		det, err := LoadYardFeatures(o.Build+".yards.geojson", frame)
		if err != nil {
			return nil, fmt.Errorf("yards drawn but no sidecar: %w", err)
		}
		if res.Yards = sketch.ScoreYards(net, det, frame); res.Yards != nil {
			res.Failures += res.Yards.Failures
		}
	}
	return res, nil
}

// LoadYardFeatures reads a build's .yards.geojson sidecar back into the
// scorer's shape: one DetectedYard per region, its outline, its entrance
// points and its centerlines (when the detector emits any).
func LoadYardFeatures(path string, frame geo.Frame) ([]sketch.DetectedYard, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fc struct {
		Features []struct {
			Props map[string]any  `json:"properties"`
			Geom  json.RawMessage `json:"geometry"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, err
	}
	byRegion := map[int]*sketch.DetectedYard{}
	order := []int{}
	get := func(id int) *sketch.DetectedYard {
		if d, ok := byRegion[id]; ok {
			return d
		}
		d := &sketch.DetectedYard{ID: fmt.Sprint(id)}
		byRegion[id] = d
		order = append(order, id)
		return d
	}
	for _, f := range fc.Features {
		rid := 0
		if v, ok := f.Props["region"].(float64); ok {
			rid = int(v)
		}
		var g struct {
			Type   string          `json:"type"`
			Coords json.RawMessage `json:"coordinates"`
		}
		if err := json.Unmarshal(f.Geom, &g); err != nil {
			continue
		}
		switch f.Props["kind"] {
		case "yard":
			var rings [][][2]float64
			if json.Unmarshal(g.Coords, &rings) != nil || len(rings) == 0 {
				continue
			}
			ring := rings[0]
			// the sidecar repeats the first vertex; the scorer's rings do not
			if n := len(ring); n > 1 && ring[0] == ring[n-1] {
				ring = ring[:n-1]
			}
			d := get(rid)
			d.Outline = d.Outline[:0]
			for _, c := range ring {
				d.Outline = append(d.Outline, frame.ToXY(geo.LL{Lon: c[0], Lat: c[1]}))
			}
		case "yard_entrance":
			var c [2]float64
			if json.Unmarshal(g.Coords, &c) != nil {
				continue
			}
			d := get(rid)
			d.Entrances = append(d.Entrances, frame.ToXY(geo.LL{Lon: c[0], Lat: c[1]}))
		case "yard_centerline":
			var cs [][2]float64
			if json.Unmarshal(g.Coords, &cs) != nil || len(cs) < 2 {
				continue
			}
			pts := make([]geo.Pt, len(cs))
			for i, c := range cs {
				pts[i] = frame.ToXY(geo.LL{Lon: c[0], Lat: c[1]})
			}
			d := get(rid)
			d.Centerlines = append(d.Centerlines, geo.NewLine(pts))
		}
	}
	out := make([]sketch.DetectedYard, 0, len(order))
	for _, id := range order {
		out = append(out, *byRegion[id])
	}
	return out, nil
}

func FrameOf(ways []osm.Way) geo.Frame {
	minLon, minLat := 180.0, 90.0
	maxLon, maxLat := -180.0, -90.0
	for _, w := range ways {
		for _, c := range w.Coords {
			minLon, maxLon = min(minLon, c.Lon), max(maxLon, c.Lon)
			minLat, maxLat = min(minLat, c.Lat), max(maxLat, c.Lat)
		}
	}
	return geo.NewFrame(geo.LL{Lon: (minLon + maxLon) / 2, Lat: (minLat + maxLat) / 2})
}

type feature struct {
	Type  string         `json:"type"`
	Props map[string]any `json:"properties"`
	Geom  geomJSON       `json:"geometry"`
}

type geomJSON struct {
	Type   string          `json:"type"`
	Coords json.RawMessage `json:"coordinates"`
}

type collection struct {
	Type     string    `json:"type"`
	Features []feature `json:"features"`
}

func lineFeature(props map[string]any, l *geo.Line, step float64, frame geo.Frame) (feature, bool) {
	// cap any one feature at ~50k vertices by widening the step on long
	// lines: an 8 m resample of a continental path is half a million
	// points, and 146 of them once wrote a 35 GB paths.geojson (whose
	// write time was misread as SPLIT slowness for two builds running).
	// City-scale lines (< 400 km at the 8 m step) are untouched.
	if need := l.Len() / 50_000; need > step {
		step = need
	}
	var cs [][2]float64
	for _, p := range l.Resample(step) {
		ll := frame.ToLL(p)
		cs = append(cs, [2]float64{ll.Lon, ll.Lat})
	}
	raw, _ := json.Marshal(cs)
	return feature{Type: "Feature", Props: props,
		Geom: geomJSON{Type: "LineString", Coords: raw}}, len(cs) >= 2
}

func writeFC(path string, fc collection) error {
	i := 0
	return writeFCSeq(path, func() (feature, bool) {
		if i >= len(fc.Features) {
			return feature{}, false
		}
		f := fc.Features[i]
		i++
		return f, true
	})
}

// writeFCSeq streams a FeatureCollection to disk one feature at a time,
// pulling each from next(). It exists because the whole-document
// json.Marshal this replaced held every feature AND a doubling output
// buffer at once — at continental scale the strands dump is most of a
// gigabyte of text, and the profile showed Marshal + bytes.growSlice at
// 8 GB cumulative in a 21-second windowed build. Producers that generate
// features lazily (writeStrands, writePaths) keep exactly one in memory.
// The byte stream matches Marshal's: same structs, same field order, and
// "features":null when there are none.
func writeFCSeq(path string, next func() (feature, bool)) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	w.WriteString(`{"type":"FeatureCollection","features":`)
	n := 0
	for {
		ft, ok := next()
		if !ok {
			break
		}
		if n == 0 {
			w.WriteByte('[')
		} else {
			w.WriteByte(',')
		}
		raw, err := json.Marshal(&ft)
		if err != nil {
			f.Close()
			return err
		}
		if _, err := w.Write(raw); err != nil {
			f.Close()
			return err
		}
		n++
	}
	if n == 0 {
		w.WriteString("null}")
	} else {
		w.WriteString("]}")
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func writeStrands(path string, strands []bundle.Strand, frame geo.Frame) error {
	i := 0
	return writeFCSeq(path, func() (feature, bool) {
		for i < len(strands) {
			s := strands[i]
			i++
			if f, ok := lineFeature(map[string]any{
				"kind": "strand", "strand": s.ID, "len_m": int(s.Line.Len()),
			}, s.Line, 10, frame); ok {
				return f, true
			}
		}
		return feature{}, false
	})
}

func writePaths(path string, paths []stages.Path, frame geo.Frame) error {
	i := 0
	return writeFCSeq(path, func() (feature, bool) {
		for i < len(paths) {
			p := paths[i]
			i++
			gaps := 0
			for _, w := range p.WayIDs {
				if w == "gap" {
					gaps++
				}
			}
			props := map[string]any{
				"kind": "path", "route": p.Pattern.Route.ID,
				"label": p.Pattern.Route.ShortName,
				"color": p.Pattern.Route.Color, "shape": p.Pattern.ShapeID,
				"trips": p.Pattern.Trips, "gaps": gaps,
				"len_m": int(p.Line.Len()),
			}
			if p.Guide != "" {
				props["guide"] = p.Guide
			}
			if f, ok := lineFeature(props, p.Line, 8, frame); ok {
				return f, true
			}
		}
		return feature{}, false
	})
}

// writeNetwork dumps the SPLIT graph: segment centerlines (trackcenter
// layer) and junction nodes with degree (nodes layer). This pair is ALSO
// the public corridor-graph input contract (docs/CORRIDORS.md) — feeding
// them back through `chart --corridors` must reproduce the same map — so
// two things are load-bearing here and not merely cosmetic.
//
// `node` on every point and `from`/`to` on every edge: node identity is
// explicit, and a reader never has to guess topology by snapping
// coordinates. The dump used to carry `degree` alone, which made the
// round trip ambiguous exactly where it matters — a throat where four
// endpoints sit within a metre of each other.
//
// Edges emit their OWN vertices rather than a resample. The 8 m resample
// this used to do was fine for a debug layer and lossy as an input
// format: every junction corner came back rounded off, so a re-chart of
// a dumped network was not the same network.
func writeNetwork(out string, net *stages.Network, frame geo.Frame) error {
	fc := collection{Type: "FeatureCollection"}
	for ei, e := range net.Edges {
		l := geo.NewLine(e.Pts)
		props := map[string]any{
			"kind": "segment", "edge": ei,
			"from": e.From, "to": e.To,
			"routes": strings.Join(e.Routes, ","), "nroutes": len(e.Routes),
			"tracks": e.Tracks, "gap": e.Gap, "len_m": int(l.Len()),
		}
		if e.OneWay != "" {
			props["oneway"] = e.OneWay
		}
		if f, ok := vertexFeature(props, l, frame); ok {
			fc.Features = append(fc.Features, f)
		}
	}
	if err := writeFC(out+".trackcenter.geojson", fc); err != nil {
		return err
	}
	nfc := collection{Type: "FeatureCollection"}
	for ni, n := range net.Nodes {
		ll := frame.ToLL(n.At)
		raw, _ := json.Marshal([2]float64{ll.Lon, ll.Lat})
		nfc.Features = append(nfc.Features, feature{
			Type:  "Feature",
			Props: map[string]any{"node": ni, "degree": len(n.Adj)},
			Geom:  geomJSON{Type: "Point", Coords: raw},
		})
	}
	return writeFC(out+".nodes.geojson", nfc)
}

// WriteSegmentsGeoJSON emits the parchment transit_line_segments contract.
func WriteSegmentsGeoJSON(path string, segs []stages.Segment, frame geo.Frame) error {
	fc := collection{Type: "FeatureCollection"}
	for si, s := range segs {
		// FAIR emits visually-smoothed polylines — resampling at a coarse
		// step would re-facet every rounded corner. Emit vertices as-is.
		if f, ok := vertexFeature(map[string]any{
			"seg": si, "kind": s.Kind,
			"color": s.Color, "route_color": s.Color,
			"routes": strings.Join(s.Routes, ","), "label": s.Label,
			"route_type": s.RouteType, "mode": s.Mode,
			"slot": s.Slot, "nslots": s.NSlots,
			"offset_px":   s.OffsetPx,
			"off_from_px": s.OffFromPx,
			"off_to_px":   s.OffToPx,
			"band_min":    s.BandMin, "band_max": s.BandMax,
			"len_m": int(s.Line.Len()),
		}, s.Line, frame); ok {
			if len(s.Ways) > 0 {
				f.Props["ways"] = strings.Join(s.Ways, ",")
			}
			if len(s.Acts) > 0 {
				f.Props["acts"] = strings.Join(s.Acts, ";")
				if idx := actsIndex(s.Routes, len(s.Acts)); idx != "" {
					f.Props["ridx"] = idx
				}
			}
			fc.Features = append(fc.Features, f)
		}
	}
	return writeFC(path, fc)
}

// actsIndex names each route's slot in the `acts` string: "A=00;C=01;E=02".
//
// `acts` is aligned to `routes` and every mask is the same width, so slot
// i starts at a fixed stride — a consumer that knows i can read one route's
// mask exactly. What it cannot do is FIND i: a filter expression can slice
// a string at a computed offset but cannot count the commas before a token,
// and route ids are not fixed width. So the index is published instead of
// re-derived, two digits per route, which is a fifth of what repeating the
// masks per route would cost.
//
// Two digits is enough by construction: ACTS_MAX_ROUTES is 16, and a
// segment carrying more masks than routes (or fewer) is not indexable at
// all — better to omit the field than to name a slot that is not there.
func actsIndex(routes []string, masks int) string {
	if len(routes) != masks || len(routes) > 99 {
		return ""
	}
	var b strings.Builder
	for i, r := range routes {
		if r == "" || strings.ContainsAny(r, ";=") {
			return "" // a delimiter inside an id would break every lookup
		}
		if i > 0 {
			b.WriteByte(';')
		}
		fmt.Fprintf(&b, "%s=%02d", r, i)
	}
	return b.String()
}

// vertexFeature emits a line's own vertices (no resampling).
func vertexFeature(props map[string]any, l *geo.Line, frame geo.Frame) (feature, bool) {
	var cs [][2]float64
	for _, p := range l.Pts {
		ll := frame.ToLL(p)
		cs = append(cs, [2]float64{ll.Lon, ll.Lat})
	}
	raw, _ := json.Marshal(cs)
	return feature{Type: "Feature", Props: props,
		Geom: geomJSON{Type: "LineString", Coords: raw}}, len(cs) >= 2
}

// LoadBuildFeatures reads a segments GeoJSON for scoring (z15 band only).
func LoadBuildFeatures(path string, frame geo.Frame) ([]sketch.BuildFeature, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fc struct {
		Features []struct {
			Props    map[string]any `json:"properties"`
			Geometry struct {
				Type   string       `json:"type"`
				Coords [][2]float64 `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, err
	}
	var out []sketch.BuildFeature
	for _, f := range fc.Features {
		if f.Geometry.Type != "LineString" || len(f.Geometry.Coords) < 2 {
			continue
		}
		if bm, ok := f.Props["band_max"].(float64); ok && bm < 15 {
			continue
		}
		if bm, ok := f.Props["band_min"].(float64); ok && bm > 15 {
			continue
		}
		// score the modes the sketches actually draw (rapid transit).
		// The gates are blind to mode and the sketch is subway-only:
		// a one-way bus couplet carrying one route on two streets fires
		// the dup lens, LIRR's Atlantic Branch "covers" the green line,
		// and street corners near corridors read as spikes — a metro-only
		// subset of the same build scores exactly the rail-only baseline.
		// When a sketch grows non-rapid lines, its lines need a mode field
		// and this filter follows it.
		if md, ok := f.Props["mode"].(string); ok && md != "metro" && md != "tram" {
			continue
		}
		pts := make([]geo.Pt, len(f.Geometry.Coords))
		for i, c := range f.Geometry.Coords {
			pts[i] = frame.ToXY(geo.LL{Lon: c[0], Lat: c[1]})
		}
		var rts []string
		if rs, _ := f.Props["routes"].(string); rs != "" {
			rts = strings.Split(rs, ",")
		}
		out = append(out, sketch.BuildFeature{Routes: rts, Line: geo.NewLine(pts)})
	}
	return out, nil
}

// LoadServiceInfo reads the weekly service picture for a city's whole feed
// list under the pipeline's own mode policy: a scenario may contain any
// DRAWABLE pattern, but is derived from the rail family only (bus
// timetables would shatter the week into near-identical maps). The atlas
// and the CLI must both call this — deriving under different predicates
// would give the same service two different scenario ids.
func LoadServiceInfo(gtfsPaths string) (*gtfs.ServiceInfo, error) {
	return gtfs.LoadServiceFeeds(gtfsPaths, gtfs.ServiceOpts{
		Drawable: func(t int) bool { return mode.Of(t).Drawable() },
		Derive: func(t int) bool {
			c := mode.Of(t)
			return c.Drawable() && c != mode.Bus
		},
	})
}

// onestopByPrefix resolves ChartOpts.Onestop (keyed by zip basename)
// into the feed prefixes loadFeeds stamps on ids: "" for the primary,
// "f1", "f2"… for overlays, in comma-list order — the SAME order
// loadFeeds numbers them, so the two cannot disagree about which feed
// "f1" is. Nil in, nil out.
func onestopByPrefix(gtfsPaths string, byKey map[string]string) map[string]string {
	if len(byKey) == 0 || gtfsPaths == "" {
		return nil
	}
	out := map[string]string{}
	for i, p := range strings.Split(gtfsPaths, ",") {
		key := strings.TrimSuffix(filepath.Base(strings.TrimSpace(p)), ".zip")
		os, ok := byKey[key]
		if !ok || os == "" {
			continue
		}
		if i == 0 {
			out[""] = os
		} else {
			out[fmt.Sprintf("f%d", i)] = os
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// loadFeeds loads and merges every feed in the comma list. Overlay route
// ids are prefixed f<i>: unconditionally — deterministic, and route ids
// only surface in the routes prop; labels come from short names.
func loadFeeds(o ChartOpts, paths string, cover float64,
	keep func(gtfs.Route) bool) (*gtfs.Feed, error) {

	// route_type REPAIRS (style.Entity.RouteType) apply here, at the
	// mouth of the pipeline: the drawable predicate itself judges the
	// repaired type, so a mistyped route is neither dropped nor classed
	// wrong anywhere downstream.
	repair := func(r gtfs.Route) gtfs.Route {
		if sty := o.Style; sty != nil && sty.AnyRouteType() {
			if t, ok := sty.RouteTypeOf(
				[]string{r.ID, r.ShortName, r.LongName}, []string{r.Agency}); ok {
				r.Type = t
			}
		}
		return r
	}
	if o.Style != nil {
		inner := keep
		keep = func(r gtfs.Route) bool {
			r = repair(r)
			if o.Style.RouteHidden(
				[]string{r.ID, r.ShortName, r.LongName}, []string{r.Agency}) {
				return false
			}
			return inner(r)
		}
	}
	finish := func(f *gtfs.Feed, err error) (*gtfs.Feed, error) {
		if err != nil || o.Style == nil || !o.Style.AnyRouteType() {
			return f, err
		}
		for id, r := range f.Routes {
			f.Routes[id] = repair(r)
		}
		for i := range f.Patterns {
			f.Patterns[i].Route = repair(f.Patterns[i].Route)
		}
		return f, nil
	}

	if len(o.GTFSInline) > 0 {
		return finish(gtfs.LoadTables(o.GTFSInline, cover, keep))
	}
	parts := strings.Split(paths, ",")
	base, err := gtfs.LoadFiltered(strings.TrimSpace(parts[0]), cover, keep)
	if err != nil {
		return nil, err
	}
	for i, p := range parts[1:] {
		p = strings.TrimSpace(p)
		f, err := gtfs.LoadFiltered(p, cover, keep)
		if err != nil {
			return nil, fmt.Errorf("overlay feed %s: %w", p, err)
		}
		pre := fmt.Sprintf("f%d:", i+1)
		for id, r := range f.Routes {
			r.ID = pre + id
			if r.Agency != "" {
				r.Agency = pre + r.Agency // "1" is MNR in one feed, someone else in the next
			}
			base.Routes[r.ID] = r
		}
		for _, pat := range f.Patterns {
			pat.Route.ID = pre + pat.Route.ID
			if pat.Route.Agency != "" {
				pat.Route.Agency = pre + pat.Route.Agency
			}
			sids := make([]string, len(pat.StopIDs))
			for j, sid := range pat.StopIDs {
				sids[j] = pre + sid
			}
			pat.StopIDs = sids
			base.Patterns = append(base.Patterns, pat)
		}
		for id, name := range f.Agencies {
			base.Agencies[pre+id] = name
		}
		// stop ids collide across feeds exactly like route ids ("R16" is a
		// stop in one feed and could be anything in the next)
		for id, st := range f.Stops {
			if st.Parent != "" {
				st.Parent = pre + st.Parent
			}
			base.Stops[pre+id] = st
		}
		for _, tr := range f.Transfers {
			base.Transfers = append(base.Transfers, [2]string{pre + tr[0], pre + tr[1]})
		}
	}
	return finish(base, nil)
}

func routeSetOf(routes map[string]gtfs.Route, c mode.Class) map[string]bool {
	m := map[string]bool{}
	for id, r := range routes {
		if mode.Of(r.Type) == c {
			m[id] = true
		}
	}
	return m
}

// clipPatterns cuts every shape to the window (plus margin): each maximal
// in-window run ≥1 km becomes its own pattern piece, ending at the window
// edge the way Apple draws a line running off the map. Without this a
// national feed (Amtrak) chords across the continent as gap bridges.
// trackMargin is how far past the window track is kept: wider than the
// pattern clip's 2 km, so a clipped piece's ends still have steel to match.
const trackMargin = 0.05

// windowWays keeps the ways whose extent comes within trackMargin of the
// window. The frame is taken before this runs, so geometry is unchanged.
func windowWays(ways []osm.Way, bbox []float64) []osm.Way {
	w, s, e, n := bbox[0]-trackMargin, bbox[1]-trackMargin, bbox[2]+trackMargin, bbox[3]+trackMargin
	out := ways[:0:0]
	for _, way := range ways {
		if len(way.Coords) == 0 {
			continue
		}
		minLon, minLat := way.Coords[0].Lon, way.Coords[0].Lat
		maxLon, maxLat := minLon, minLat
		for _, ll := range way.Coords[1:] {
			minLon, maxLon = math.Min(minLon, ll.Lon), math.Max(maxLon, ll.Lon)
			minLat, maxLat = math.Min(minLat, ll.Lat), math.Max(maxLat, ll.Lat)
		}
		if maxLon >= w && minLon <= e && maxLat >= s && minLat <= n {
			out = append(out, way)
		}
	}
	return out
}

func clipPatterns(pats []gtfs.Pattern, bbox []float64) []gtfs.Pattern {
	const margin = 0.02 // ~2 km
	w, s, e, n := bbox[0]-margin, bbox[1]-margin, bbox[2]+margin, bbox[3]+margin
	inside := func(ll geo.LL) bool {
		return ll.Lon >= w && ll.Lon <= e && ll.Lat >= s && ll.Lat <= n
	}
	var out []gtfs.Pattern
	for _, pat := range pats {
		runs := [][]geo.LL{}
		var cur []geo.LL
		for _, ll := range pat.Shape {
			if inside(ll) {
				cur = append(cur, ll)
			} else if len(cur) > 0 {
				runs = append(runs, cur)
				cur = nil
			}
		}
		if len(cur) > 0 {
			runs = append(runs, cur)
		}
		if len(runs) == 1 && len(runs[0]) == len(pat.Shape) {
			out = append(out, pat) // wholly inside — untouched
			continue
		}
		for ri, run := range runs {
			if len(run) < 2 || runLenKm(run) < 1.0 {
				continue
			}
			np := pat
			np.Shape = run
			np.ShapeID = fmt.Sprintf("%s#clip%d", pat.ShapeID, ri)
			out = append(out, np)
		}
	}
	return out
}

// marginWithoutTrack measures how much of the patterns lies in the clip
// margin with no track in reach. clipPatterns keeps a shape ~2 km past the
// window so a line runs off the map; a rail extract fetched for the window
// alone has only the ways that straddle its edge out there, and a shape
// with no track under it is not matched, it is bridged. Every RER and
// Transilien line leaving Paris drew its last kilometres that way — 830 km
// bridged and 46 patterns failed in one build, 5 km and none once the
// extract covered the margin. Nothing in the output says so, so the build
// does: this is the kilometres to expect.
func marginWithoutTrack(pats []gtfs.Pattern, bbox []float64, tracks []bundle.Track, frame geo.Frame) float64 {
	const cell = 75.0 // a vertex is "on track" with rail in its 3×3 cells
	type key struct{ x, y int }
	at := func(p geo.Pt) key { return key{int(math.Floor(p.X / cell)), int(math.Floor(p.Y / cell))} }
	has := map[key]bool{}
	for _, t := range tracks {
		for _, q := range t.Line.Resample(cell / 2) {
			has[at(q)] = true
		}
	}
	bare := func(ll geo.LL) bool {
		if ll.Lon >= bbox[0] && ll.Lon <= bbox[2] && ll.Lat >= bbox[1] && ll.Lat <= bbox[3] {
			return false // inside the window a hole is the extract's own
		}
		k := at(frame.ToXY(ll))
		for dx := -1; dx <= 1; dx++ {
			for dy := -1; dy <= 1; dy++ {
				if has[key{k.x + dx, k.y + dy}] {
					return false
				}
			}
		}
		return true
	}
	km := 0.0
	for _, pat := range pats {
		for i := 1; i < len(pat.Shape); i++ {
			if bare(pat.Shape[i-1]) && bare(pat.Shape[i]) {
				km += runLenKm(pat.Shape[i-1 : i+1])
			}
		}
	}
	return km
}

// excludePatterns is clipPatterns inverted: cut every shape AGAINST the
// windows, keeping the maximal runs outside all of them. This is how a
// continental feed cedes territory to a GROUP build that draws it there
// — the group clips the feed TO its window, the feed's own build clips
// it OUT, and the two meet at the same margin line, so the world draws
// the railroad exactly once. The cut lands wherever the group boundary
// does, which by construction is lone-trunk territory between networks.
func excludePatterns(pats []gtfs.Pattern, windows [][]float64) []gtfs.Pattern {
	const margin = 0.02 // the same ~2 km line clipPatterns cuts at
	inAny := func(ll geo.LL) bool {
		for _, b := range windows {
			if ll.Lon >= b[0]-margin && ll.Lon <= b[2]+margin &&
				ll.Lat >= b[1]-margin && ll.Lat <= b[3]+margin {
				return true
			}
		}
		return false
	}
	var out []gtfs.Pattern
	for _, pat := range pats {
		runs := [][]geo.LL{}
		var cur []geo.LL
		for _, ll := range pat.Shape {
			if !inAny(ll) {
				cur = append(cur, ll)
			} else if len(cur) > 0 {
				runs = append(runs, cur)
				cur = nil
			}
		}
		if len(cur) > 0 {
			runs = append(runs, cur)
		}
		if len(runs) == 1 && len(runs[0]) == len(pat.Shape) {
			out = append(out, pat) // wholly outside — untouched
			continue
		}
		for ri, run := range runs {
			if len(run) < 2 || runLenKm(run) < 1.0 {
				continue
			}
			np := pat
			np.Shape = run
			np.ShapeID = fmt.Sprintf("%s#exc%d", pat.ShapeID, ri)
			out = append(out, np)
		}
	}
	return out
}

// trimToWindows cuts the DRAWN geometry back to the same margin line the
// shapes were cut at. clipPatterns and excludePatterns are exact inverses
// on shape vertices, so a group and the feed it borrows from meet cleanly
// — but neither draws its shapes. Both draw the MATCH walk, and a walk
// runs to the end of the OSM way it is standing on, which is past the
// last shape vertex by however long that way happens to be. Both sides
// overshoot, so both draw the same rails through the seam: at Kimmswick
// the Texas Eagle came out as two parallel lines, the group's and
// Amtrak's own, for the width of the margin band.
//
// The window is the authority. Inside it the group draws; outside it the
// feed's own build does. A steady or a bridge is cut at the line — its
// offset is constant along its length, so a cut leaves both halves
// truthful. A transition is kept or dropped whole: its offset eases over
// line-progress and half an ease is not a shorter ease, it is a wrong one.
func trimToWindows(segs []stages.Segment, frame geo.Frame, bbox []float64, exclude [][]float64) []stages.Segment {
	const margin = 0.02 // the same ~2 km line clipPatterns cuts at
	in := func(b []float64, ll geo.LL) bool {
		return ll.Lon >= b[0]-margin && ll.Lon <= b[2]+margin &&
			ll.Lat >= b[1]-margin && ll.Lat <= b[3]+margin
	}
	keep := func(p geo.Pt) bool {
		ll := frame.ToLL(p)
		if len(bbox) == 4 && !in(bbox, ll) {
			return false
		}
		for _, w := range exclude {
			if in(w, ll) {
				return false
			}
		}
		return true
	}
	out := segs[:0:0]
	for _, sg := range segs {
		pts := sg.Line.Pts
		if len(pts) < 2 {
			continue
		}
		if sg.Kind == "transition" {
			if keep(pts[len(pts)/2]) {
				out = append(out, sg)
			}
			continue
		}
		var run []geo.Pt
		flush := func() {
			if len(run) > 1 {
				ns := sg
				ns.Line = geo.NewLine(run)
				if ns.Line.Len() >= 1 {
					out = append(out, ns)
				}
			}
			run = nil
		}
		for _, p := range pts {
			if keep(p) {
				run = append(run, p)
			} else {
				flush()
			}
		}
		flush()
	}
	return out
}

func runLenKm(run []geo.LL) float64 {
	km := 0.0
	midLat := run[0].Lat * math.Pi / 180
	for i := 1; i < len(run); i++ {
		dx := (run[i].Lon - run[i-1].Lon) * 111.32 * math.Cos(midLat)
		dy := (run[i].Lat - run[i-1].Lat) * 110.54
		km += math.Hypot(dx, dy)
	}
	return km
}

// serviceInfoFor reads the weekly service picture for a build. An
// inline feed has no path to re-open, and the service loader is
// path-based, so an in-memory feed simply builds without hours — which
// is the same best-effort path a feed with no calendar already takes,
// and exactly what an authored network has anyway.
func serviceInfoFor(o ChartOpts) (*gtfs.ServiceInfo, error) {
	if len(o.GTFSInline) > 0 {
		return nil, fmt.Errorf("inline tables carry no service calendar")
	}
	return LoadServiceInfo(o.GTFS)
}

// unmatchedGap: how much of a matched path is bridge rather than track,
// and whether that fails the match gate — a quarter of the route AND a
// real distance, so an OSM pothole under one station throat does not
// fail a city.
func unmatchedGap(p stages.Path) (gap, tot float64, bad bool) {
	for _, st := range p.Steps {
		if st.Piece == -1 && st.Gap != nil && !st.OnTrack {
			gap += st.Gap.Len()
		}
	}
	tot = p.Line.Len()
	return gap, tot, tot > 0 && gap/tot > 0.25 && gap > 2000
}
