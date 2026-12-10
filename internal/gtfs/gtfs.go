// Package gtfs reads GTFS static zips directly — no database. routes.txt,
// trips.txt, shapes.txt are all portolan needs for line geometry; stops come
// later with the stations stage.
package gtfs

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/alexwohlbruck/portolan/internal/geo"
)

type Route struct {
	ID        string
	ShortName string
	LongName  string
	Color     string // hex without '#', GTFS convention
	// TextColor: route_text_color — what the agency prints ON the
	// bullet. Standard GTFS and widely populated, and the only place
	// the answer actually lives: luminance guessing gets NYC's yellow
	// N·Q·R·W right and gets a mid-tone brand colour wrong about as
	// often as not. Empty falls back to the luminance rule.
	TextColor string
	Type      int    // GTFS route_type
	Agency    string // agency_id — trunk-key fallback for colorless regional
	// SortOrder: route_sort_order, the feed's own presentation order
	// (MBTA, TriMet and PATH ship it); -1 when absent.
	SortOrder int
}

// Pattern is one distinct (route, shape) service pattern.
type Pattern struct {
	Route   Route
	ShapeID string
	Trips   int      // how many trips ride this shape (for coverage pruning)
	Shape   []geo.LL // ordered shape points
	StopIDs []string // every stop this shape serves, sorted (stations stage)
	// StopSeq is the same stops in RIDING order. StopIDs is sorted and
	// therefore says nothing about traversal; this says everything about
	// it, which is what a corridor build needs when there is no shape to
	// map-match — the stop order is the only statement of which way
	// round a fork the pattern actually goes.
	StopSeq []string
	// StopLL: where each StopSeq stop is, index for index (zero where the
	// feed gives a stop no position). Stop ids cannot say that two
	// patterns make the same calls — feeds number every platform, so the
	// two directions of one line share none — but positions can.
	StopLL []geo.LL
	// TermA/TermB: the pattern's first/last STOP locations. Shapes (and
	// the trim margin) overrun the terminal by tail trackage; these are
	// where service actually ends — the terminal-cut pass cuts here.
	TermA, TermB geo.LL
	// TermAID/TermBID: the same two stops by id. StopIDs is SORTED, so
	// the ends of a route are not recoverable from it; the stations stage
	// needs them to know which stops are termini (a line's last stop is a
	// destination, and destinations get labelled).
	TermAID, TermBID string
}

// Stop is one stops.txt record — platform or parent station. Only what
// the stations stage needs: where it is, what to call it, and how to
// group platforms under one roof.
type Stop struct {
	Name   string
	Code   string // stop_code, the number on the pole
	LL     geo.LL
	Parent string // parent_station, "" when the stop stands alone
}

type Feed struct {
	Routes   map[string]Route
	Patterns []Pattern
	Agencies map[string]string // agency_id → agency_name (labels for agency trunks)
	Stops    map[string]Stop   // stop_id → stop, platforms AND parent stations
	// Transfers: stop-id pairs a rider can transfer between without
	// paying again (transfers.txt rows with type ≠ 3). This is the
	// ground truth for which same-named stations are one complex and
	// which just share a name across the street (NYC's Rector St).
	Transfers [][2]string
}

// Load reads a GTFS zip and returns patterns covering ≥ coverFrac of each
// route's trips (agencies ship dozens of one-off shape variants; they are
// noise — LESSONS: prune, don't draw them all).
func Load(path string, coverFrac float64) (*Feed, error) {
	return LoadFiltered(path, coverFrac, nil)
}

// LoadFiltered is Load restricted to routes the keep predicate accepts
// (nil keeps everything). Filtering happens at the trips pass, so the
// stop_times sweep — by far the largest file — skips foreign trips with
// one map miss, and shapes only parse when a kept trip references them.
// Per-route coverage pruning is independent per route and downstream
// consumers re-filter by route type, so the kept routes' patterns are
// identical to an unfiltered load's.
func LoadFiltered(path string, coverFrac float64, keep func(Route) bool) (*Feed, error) {
	files, closeFeed, err := feedFiles(path)
	if err != nil {
		return nil, err
	}
	defer closeFeed()
	return loadFiles(files, path, coverFrac, keep)
}

// LoadTables is LoadFiltered over a feed held in memory — what an
// interactive caller sends instead of writing a zip to disk on every
// rebuild. See source.go.
func LoadTables(t Tables, coverFrac float64, keep func(Route) bool) (*Feed, error) {
	if err := t.Valid(); err != nil {
		return nil, err
	}
	return loadFiles(tableFiles(t), "inline tables", coverFrac, keep)
}

func loadFiles(files map[string]opener, path string, coverFrac float64,
	keep func(Route) bool) (*Feed, error) {

	need := func(name string) (opener, error) {
		if f, ok := files[name]; ok {
			return f, nil
		}
		return nil, fmt.Errorf("gtfs: %s missing %s", path, name)
	}

	feed := &Feed{Routes: map[string]Route{}, Agencies: map[string]string{},
		Stops: map[string]Stop{}}
	if af, ok := files["agency.txt"]; ok {
		if err := eachRowCols(af, []string{"agency_id", "agency_name"},
			func(v []string) {
				// agency_id is optional and small operators omit the whole
				// column — Barcelona's FGC ships agency.txt with only a
				// name. Keying on "" then made the sole-agency backfill
				// below a no-op, every route kept an empty agency, and
				// agency trunking silently fell back to COLOUR: seven FGC
				// commuter lines drew as seven parallel ribbons down one
				// corridor instead of one trunk. The name is the natural
				// key, and it is what the config matches on anyway.
				id := v[0]
				if id == "" {
					id = v[1]
				}
				feed.Agencies[id] = v[1]
			}); err != nil {
			return nil, err
		}
	}

	// phase 1: routes ∥ stops (independent files, own maps)
	rf, err := need("routes.txt")
	if err != nil {
		return nil, err
	}
	stopLL := map[string]geo.LL{}
	var wg sync.WaitGroup
	var routesErr, stopsErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		routesErr = eachRowCols(rf, []string{"route_id", "route_type",
			"route_short_name", "route_long_name", "route_color", "agency_id",
			"route_sort_order", "route_text_color"},
			func(v []string) {
				t, _ := strconv.Atoi(v[1])
				so := -1
				if v[6] != "" {
					if n, err := strconv.Atoi(v[6]); err == nil {
						so = n
					}
				}
				feed.Routes[v[0]] = Route{
					ID: v[0], ShortName: v[2], LongName: v[3],
					Color: v[4], Type: t, Agency: v[5], SortOrder: so,
					TextColor: strings.TrimPrefix(v[7], "#"),
				}
			})
	}()
	// terminal stops per shape: service ends at the last stop — anything
	// beyond it (relay loops, turnaround pockets: the Bowling Green
	// balloon, the E 146 St lasso) is train movement, not transit, and
	// must not draw. stops.txt + a stop_times sweep give each shape its
	// first/last stop location.
	if sf, err := need("stops.txt"); err == nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stopsErr = eachRowCols(sf,
				[]string{"stop_id", "stop_lat", "stop_lon", "stop_name", "parent_station", "stop_code"},
				func(v []string) {
					lat, e1 := strconv.ParseFloat(v[1], 64)
					lon, e2 := strconv.ParseFloat(v[2], 64)
					if e1 == nil && e2 == nil {
						// cloned: a kept field pins its whole source row
						sid := strings.Clone(v[0])
						stopLL[sid] = geo.LL{Lon: lon, Lat: lat}
						feed.Stops[sid] = Stop{Name: strings.Clone(v[3]), Code: strings.Clone(v[5]),
							LL: geo.LL{Lon: lon, Lat: lat}, Parent: strings.Clone(v[4])}
					}
				})
		}()
	}
	wg.Wait()
	if routesErr != nil {
		return nil, routesErr
	}
	if stopsErr != nil {
		return nil, stopsErr
	}
	// transfers.txt is small and optional — read it inline
	if tf, ok := files["transfers.txt"]; ok {
		if err := eachRowCols(tf, []string{"from_stop_id", "to_stop_id", "transfer_type"},
			func(v []string) {
				if v[0] != "" && v[1] != "" && v[2] != "3" {
					feed.Transfers = append(feed.Transfers, [2]string{v[0], v[1]})
				}
			}); err != nil {
			return nil, err
		}
	}
	// agency_id is optional in routes.txt when the feed has one agency
	// (LIRR ships without the column entirely) — backfill it, or the
	// agency trunk key has nothing to hold onto
	if len(feed.Agencies) == 1 {
		var only string
		for id := range feed.Agencies {
			only = id
		}
		for id, r := range feed.Routes {
			if r.Agency == "" {
				r.Agency = only
				feed.Routes[id] = r
			}
		}
	}

	// A feed drawn on an AUTHORED corridor graph need not have a
	// timetable at all: shapes.txt is the geometry the graph replaces,
	// and a planning tool that has not scheduled anything yet ships
	// neither trips.txt nor stop_times.txt. All three are optional from
	// here down. Missing trips.txt simply means no patterns — routes and
	// stops still load, and `chart --corridors` draws from the graph's
	// own route membership.
	tf, hasTrips := files["trips.txt"]
	_, hasShapes := files["shapes.txt"]
	if !hasTrips {
		return feed, nil
	}
	type key struct{ route, shape string }
	tripCount := map[key]int{}
	tripShape := map[string]string{}
	// tripRoute is only populated SHAPELESS: there, a pattern is a
	// distinct ordered stop sequence rather than a distinct shape, so
	// grouping needs each kept trip's route. Shaped feeds skip it —
	// on Chicago that map would be 5.8M entries for nothing.
	tripRoute := map[string]string{}
	// keep() runs style resolution — allocations per candidate id — and
	// is a pure function of the route, so one verdict per route id
	// serves every one of that route's trips. Retained ids are interned
	// (route/shape repeat endlessly) or cloned (trip ids are distinct),
	// so no kept string pins its source row.
	keepVerdict := map[string]bool{}
	tin := map[string]string{}
	tintern := func(x string) string {
		if c, ok := tin[x]; ok {
			return c
		}
		c := strings.Clone(x)
		tin[c] = c
		return c
	}
	if err := eachRowCols(tf, []string{"route_id", "shape_id", "trip_id"},
		func(v []string) {
			if keep != nil {
				kv, ok := keepVerdict[v[0]]
				if !ok {
					kv = keep(feed.Routes[v[0]])
					keepVerdict[tintern(v[0])] = kv
				}
				if !kv {
					return
				}
			}
			if !hasShapes {
				tripRoute[strings.Clone(v[2])] = tintern(v[0])
				return
			}
			if v[1] != "" {
				tripCount[key{tintern(v[0]), tintern(v[1])}]++
				tripShape[strings.Clone(v[2])] = tintern(v[1])
			}
		}); err != nil {
		return nil, err
	}
	shapeNeeded := map[string]bool{}
	for k := range tripCount {
		shapeNeeded[k.shape] = true
	}

	// phase 3: stop_times ∥ shapes (both keyed off the kept trips)
	type ends struct {
		firstSeq, lastSeq   int
		firstStop, lastStop string
		ok                  bool
	}
	shapeEnds := map[string]*ends{}
	// tripEnds: the same, per trip — see widestEnds below
	tripEnds := map[string]*ends{}
	shapeStops := map[string]map[string]bool{}
	// shapeOrder is the stop sequence BY stop_sequence number, which
	// StopIDs (sorted) throws away. Keyed by seq rather than appended so
	// that the many trips sharing a shape collapse instead of
	// concatenating, and so a loop pattern calling twice at one stop
	// keeps both calls.
	shapeOrder := map[string]map[int]string{}
	// tripOrder is the same thing per TRIP, for shapeless feeds where
	// the sequence IS the pattern key. Bounded by the kept trips, which
	// is why it is only filled when there are no shapes to key on.
	tripOrder := map[string]map[int]string{}
	type spt struct {
		seq int
		ll  geo.LL
	}
	shapes := map[string][]spt{}
	var stErr, shErr error
	if stf, ok := files["stop_times.txt"]; ok && len(stopLL) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sin := map[string]string{} // sweep-local: runs beside the shapes sweep
			sintern := func(x string) string {
				if c, ok := sin[x]; ok {
					return c
				}
				c := strings.Clone(x)
				sin[c] = c
				return c
			}
			stErr = eachRowCols(stf, []string{"trip_id", "stop_sequence", "stop_id"},
				func(v []string) {
					seq, err := strconv.Atoi(v[1])
					if err != nil {
						return
					}
					sid := sintern(v[2])
					if !hasShapes {
						if _, kept := tripRoute[v[0]]; !kept {
							return
						}
						to := tripOrder[v[0]]
						if to == nil {
							to = map[int]string{}
							tripOrder[strings.Clone(v[0])] = to
						}
						to[seq] = sid
						return
					}
					shape, ok := tripShape[v[0]]
					if !ok {
						return
					}
					e := shapeEnds[shape]
					if e == nil {
						e = &ends{}
						shapeEnds[shape] = e
					}
					if shapeStops[shape] == nil {
						shapeStops[shape] = map[string]bool{}
						shapeOrder[shape] = map[int]string{}
					}
					shapeStops[shape][sid] = true
					shapeOrder[shape][seq] = sid
					if !e.ok || seq < e.firstSeq {
						e.firstSeq, e.firstStop = seq, sid
					}
					if !e.ok || seq > e.lastSeq {
						e.lastSeq, e.lastStop = seq, sid
					}
					e.ok = true
					te := tripEnds[v[0]]
					if te == nil {
						te = &ends{}
						tripEnds[v[0]] = te
					}
					if !te.ok || seq < te.firstSeq {
						te.firstSeq, te.firstStop = seq, sid
					}
					if !te.ok || seq > te.lastSeq {
						te.lastSeq, te.lastStop = seq, sid
					}
					te.ok = true
				})
		}()
	}
	if sf2, ok := files["shapes.txt"]; ok {
		wg.Add(1)
		go func() {
			defer wg.Done()
			shErr = eachRowCols(sf2, []string{"shape_id", "shape_pt_lat",
				"shape_pt_lon", "shape_pt_sequence"},
				func(v []string) {
					if keep != nil && !shapeNeeded[v[0]] {
						return
					}
					lat, e1 := strconv.ParseFloat(v[1], 64)
					lon, e2 := strconv.ParseFloat(v[2], 64)
					seq, e3 := strconv.Atoi(v[3])
					if e1 == nil && e2 == nil && e3 == nil {
						id := v[0]
						pts, ok := shapes[id]
						if !ok {
							id = strings.Clone(id)
						}
						shapes[id] = append(pts, spt{seq, geo.LL{Lon: lon, Lat: lat}})
					}
				})
		}()
	}
	wg.Wait()
	if stErr != nil {
		return nil, stErr
	}
	if shErr != nil {
		return nil, shErr
	}
	for id := range shapes {
		s := shapes[id]
		sort.Slice(s, func(i, j int) bool { return s[i].seq < s[j].seq })
		shapes[id] = s
	}
	// A shape's terminals are NOT the stops with its lowest and highest
	// stop_sequence. Sequence numbers are per trip, and short-turn trips
	// ride the same shape_id as the full run: LA Metro's eastbound E Line
	// shape carries 750 trips from Downtown Santa Monica and 29 that start
	// three stops in at Expo/Bundy, every one of them numbered from 1 —
	// whichever row was read first named the terminal, and the line was
	// drawn without its last 4 km to the coast. Where the trips on a shape
	// disagree about where it starts or ends, the ends that reach furthest
	// along the shape are the shape's.
	if hasShapes {
		firsts, lasts := map[string]map[string]bool{}, map[string]map[string]bool{}
		for tid, te := range tripEnds {
			sh := tripShape[tid]
			if firsts[sh] == nil {
				firsts[sh], lasts[sh] = map[string]bool{}, map[string]bool{}
			}
			firsts[sh][te.firstStop] = true
			lasts[sh][te.lastStop] = true
		}
		for sh, e := range shapeEnds {
			if len(firsts[sh]) < 2 && len(lasts[sh]) < 2 {
				continue
			}
			raw := shapes[sh]
			if len(raw) < 2 {
				continue
			}
			pts := make([]geo.LL, len(raw))
			for i, sp := range raw {
				pts[i] = sp.ll
			}
			if f, ok := widestEnd(pts, firsts[sh], stopLL, true); ok {
				e.firstStop = f
			}
			if l, ok := widestEnd(pts, lasts[sh], stopLL, false); ok {
				e.lastStop = l
			}
		}
	}
	// SHAPELESS: fold the per-trip sequences into patterns. Two trips
	// with the same ordered stop list are the same pattern, exactly as
	// two trips with the same shape_id are — the synthetic id is a hash
	// of the sequence, so it is stable across runs and across feeds.
	if !hasShapes {
		for tid, seqs := range tripOrder {
			rid, ok := tripRoute[tid]
			if !ok || len(seqs) < 2 {
				continue
			}
			order := orderedStops(seqs)
			sid := "seq:" + seqHash(order)
			if shapeOrder[sid] == nil {
				shapeOrder[sid] = seqs
				shapeStops[sid] = map[string]bool{}
				for _, s := range order {
					shapeStops[sid][s] = true
				}
				shapeEnds[sid] = &ends{ok: true,
					firstStop: order[0], lastStop: order[len(order)-1]}
			}
			tripCount[key{rid, sid}]++
		}
	}

	// per route: keep the largest patterns until coverFrac of trips covered
	byRoute := map[string][]Pattern{}
	for k, n := range tripCount {
		r, ok := feed.Routes[k.route]
		if !ok {
			continue
		}
		var pts []geo.LL
		if raw, ok := shapes[k.shape]; ok && len(raw) >= 2 {
			pts = make([]geo.LL, len(raw))
			for i, sp := range raw {
				pts[i] = sp.ll
			}
			if e := shapeEnds[k.shape]; e != nil && e.ok {
				var via []geo.LL
				for _, sid := range orderedStops(shapeOrder[k.shape]) {
					via = append(via, stopLL[sid])
				}
				pts = trimToStops(pts, stopLL[e.firstStop], stopLL[e.lastStop], via)
				var sll []geo.LL
				for sid := range shapeStops[k.shape] {
					if ll, ok := stopLL[sid]; ok {
						sll = append(sll, ll)
					}
				}
				pts = exciseLoops(pts, sll)
			}
			if len(pts) < 2 {
				continue
			}
		} else if hasShapes {
			// a shaped feed whose shape did not parse has no geometry
			// and no substitute — same as before
			continue
		}
		var sids []string
		for sid := range shapeStops[k.shape] {
			sids = append(sids, sid)
		}
		sort.Strings(sids)
		pat := Pattern{
			Route: r, ShapeID: k.shape, Trips: n, Shape: pts, StopIDs: sids,
			StopSeq: orderedStops(shapeOrder[k.shape]),
		}
		pat.StopLL = make([]geo.LL, len(pat.StopSeq))
		for i, sid := range pat.StopSeq {
			pat.StopLL[i] = stopLL[sid]
		}
		if e := shapeEnds[k.shape]; e != nil && e.ok {
			pat.TermA, pat.TermB = stopLL[e.firstStop], stopLL[e.lastStop]
			pat.TermAID, pat.TermBID = e.firstStop, e.lastStop
		}
		byRoute[k.route] = append(byRoute[k.route], pat)
	}
	// deterministic route order and trip-count tie-break: map iteration and
	// an unstable sort let equal-trip patterns swap runs, flipping which
	// shapes make the coverage cut (and every downstream emission order)
	routeIDs := make([]string, 0, len(byRoute))
	for rid := range byRoute {
		routeIDs = append(routeIDs, rid)
	}
	sort.Strings(routeIDs)
	for _, rid := range routeIDs {
		pats := byRoute[rid]
		sort.Slice(pats, func(i, j int) bool {
			if pats[i].Trips != pats[j].Trips {
				return pats[i].Trips > pats[j].Trips
			}
			return pats[i].ShapeID < pats[j].ShapeID
		})
		total := 0
		for _, p := range pats {
			total += p.Trips
		}
		acc := 0
		for _, p := range pats {
			feed.Patterns = append(feed.Patterns, p)
			acc += p.Trips
			if float64(acc) >= coverFrac*float64(total) {
				break
			}
		}
	}
	return feed, nil
}

// widestEnd picks, from the stops that some trip on a shape starts at
// (first) or ends at, the one furthest out along the shape: the earliest
// for a start, the latest for an end. A stop is placed at the shape point
// nearest it; ties and equal positions fall to the smaller stop id, so
// the choice does not depend on map order.
func widestEnd(pts []geo.LL, cands map[string]bool, stopLL map[string]geo.LL, first bool) (string, bool) {
	kx := 111320 * math.Cos(pts[0].Lat*math.Pi/180)
	const ky = 111320.0
	arc := make([]float64, len(pts))
	for i := 1; i < len(pts); i++ {
		dx, dy := (pts[i].Lon-pts[i-1].Lon)*kx, (pts[i].Lat-pts[i-1].Lat)*ky
		arc[i] = arc[i-1] + math.Hypot(dx, dy)
	}
	ids := make([]string, 0, len(cands))
	for id := range cands {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	best, bestArc, found := "", 0.0, false
	for _, id := range ids {
		ll, ok := stopLL[id]
		if !ok || (ll == geo.LL{}) {
			continue
		}
		near, at := math.Inf(1), 0.0
		for i, p := range pts {
			dx, dy := (p.Lon-ll.Lon)*kx, (p.Lat-ll.Lat)*ky
			if d := dx*dx + dy*dy; d < near {
				near, at = d, arc[i]
			}
		}
		if !found || (first && at < bestArc) || (!first && at > bestArc) {
			best, bestArc, found = id, at, true
		}
	}
	return best, found
}

// orderedStops flattens a stop_sequence→stop_id map into riding order.
// GTFS only requires stop_sequence to increase along a trip, not to be
// contiguous or to start at any particular number, so sorting the keys
// is the only correct reading.
func orderedStops(seqs map[int]string) []string {
	if len(seqs) == 0 {
		return nil
	}
	ks := make([]int, 0, len(seqs))
	for k := range seqs {
		ks = append(ks, k)
	}
	sort.Ints(ks)
	out := make([]string, len(ks))
	for i, k := range ks {
		out[i] = seqs[k]
	}
	return out
}

// seqHash names a shapeless pattern by its stop sequence — fnv-1a, hex.
// The id has to be stable run to run (it keys activity masks and shows
// up in scenario ids), which rules out anything derived from map order.
func seqHash(order []string) string {
	h := uint64(1469598103934665603)
	for _, s := range order {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= 1099511628211
		}
		h ^= 0x1f
		h *= 1099511628211
	}
	return strconv.FormatUint(h, 16)
}

// trimToStops cuts a shape polyline to the span between its terminal
// stops: the EARLIEST point where the shape first reaches each terminal
// (within snap distance), plus a small margin. Turnaround trackage beyond
// the last stop — relay loops, yard leads — never draws (it is not
// service), and on a loop shape the earliest-arrival rule cuts exactly
// the return half.
//
// "Earliest" for the last terminal means earliest AFTER the calls before
// it. via is every stop in riding order; a shape that passes its own
// terminus on the way out is not finished there. The Circle's
// Hammersmith→Edgware Road pattern reaches Edgware Road nine stops in,
// rides the whole circle and terminates there 28 stops later — cut at
// the first pass it was 6 km of shape for 37 calls.
func trimToStops(pts []geo.LL, first, last geo.LL, via []geo.LL) []geo.LL {
	if len(pts) < 2 || (first == geo.LL{}) || (last == geo.LL{}) {
		return pts
	}
	kx := 111320 * math.Cos(pts[0].Lat*math.Pi/180)
	const ky = 111320.0
	d2 := func(a geo.LL, b geo.LL) float64 {
		dx, dy := (a.Lon-b.Lon)*kx, (a.Lat-b.Lat)*ky
		return dx*dx + dy*dy
	}
	arc := make([]float64, len(pts))
	for i := 1; i < len(pts); i++ {
		arc[i] = arc[i-1] + math.Sqrt(d2(pts[i], pts[i-1]))
	}
	// find: the first point at or past index from within snap of the
	// stop, else the nearest one there
	find := func(stop geo.LL, from int) int {
		const snap2 = 45.0 * 45.0
		best, bestI := math.Inf(1), from
		for i := from; i < len(pts); i++ {
			d := d2(pts[i], stop)
			if d <= snap2 {
				return i
			}
			if d < best {
				best, bestI = d, i
			}
		}
		return bestI
	}
	i1 := find(first, 0)
	// ride the calls in order: each is looked for only past the one
	// before, and one the shape never comes near is skipped rather than
	// trusted to its nearest point
	from := 0
	if len(via) > 2 {
		const near2 = 150.0 * 150.0
		from = i1
		for _, st := range via[1 : len(via)-1] {
			if (st == geo.LL{}) {
				continue
			}
			if k := find(st, from); d2(pts[k], st) <= near2 {
				from = k
			}
		}
	}
	a1, a2 := arc[i1], arc[find(last, from)]
	if a2 < a1 {
		a1, a2 = a2, a1
	}
	const margin = 40.0
	a1 -= margin
	a2 += margin
	if a2-a1 < 500 {
		return pts
	}
	var out []geo.LL
	for i, p := range pts {
		if arc[i] >= a1 && arc[i] <= a2 {
			out = append(out, p)
		}
	}
	if len(out) < 2 {
		return pts
	}
	return out
}

// exciseLoops removes stop-less self-returning excursions from a shape: a
// stretch that leaves the line, rings around (250–2500 m) and comes back
// within closeTol of where it left, serving NO stop on the way, is
// turnaround trackage (the Bowling Green loop rides mid-shape on THROUGH
// Woodlawn–New Lots shapes; relay rings at E 146 St) — train movement,
// not transit. Revenue loops are protected by their stops (the Chicago
// Loop has stations all the way around).
func exciseLoops(pts []geo.LL, stops []geo.LL) []geo.LL {
	if len(pts) < 4 {
		return pts
	}
	kx := 111320 * math.Cos(pts[0].Lat*math.Pi/180)
	const ky = 111320.0
	d2 := func(a, b geo.LL) float64 {
		dx, dy := (a.Lon-b.Lon)*kx, (a.Lat-b.Lat)*ky
		return dx*dx + dy*dy
	}
	const (
		closeTol = 60.0
		minRing  = 250.0
		maxRing  = 2500.0
		stopTol  = 70.0
	)
	for pass := 0; pass < 4; pass++ {
		arc := make([]float64, len(pts))
		for i := 1; i < len(pts); i++ {
			arc[i] = arc[i-1] + math.Sqrt(d2(pts[i], pts[i-1]))
		}
		cut := false
		for i := 0; i < len(pts)-2 && !cut; i++ {
			for j := i + 2; j < len(pts); j++ {
				ring := arc[j] - arc[i]
				if ring < minRing {
					continue
				}
				if ring > maxRing {
					break
				}
				if d2(pts[i], pts[j]) > closeTol*closeTol {
					continue
				}
				served := false
				for k := i + 1; k < j && !served; k++ {
					for _, sll := range stops {
						if d2(pts[k], sll) <= stopTol*stopTol {
							served = true
							break
						}
					}
				}
				if served {
					continue
				}
				pts = append(pts[:i+1], pts[j:]...)
				cut = true
				break
			}
		}
		if !cut {
			break
		}
	}
	return pts
}

// eachRowCols streams a CSV member resolving the wanted columns to indices
// once, with csv.ReuseRecord (field strings are substrings of a fresh
// per-record backing string, so retaining them is safe). Missing columns
// and short rows read as "" — the same fallback eachRow's get() applies.
func eachRowCols(open opener, cols []string, fn func(vals []string)) error {
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	r := csv.NewReader(rc)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.ReuseRecord = true
	header, err := r.Read()
	if err != nil {
		return err
	}
	if len(header) > 0 && len(header[0]) > 2 && header[0][0] == 0xEF {
		header[0] = header[0][3:]
	}
	idxs := make([]int, len(cols))
	for j, c := range cols {
		idxs[j] = -1
		for i, h := range header {
			// Metra ships "route_id, route_short_name, …" — spaces after
			// every comma, in headers AND values
			if strings.TrimSpace(h) == c {
				idxs[j] = i
				break
			}
		}
	}
	vals := make([]string, len(cols))
	for {
		row, err := r.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for j, ix := range idxs {
			if ix < 0 || ix >= len(row) {
				vals[j] = ""
			} else {
				vals[j] = strings.TrimSpace(row[ix])
			}
		}
		fn(vals)
	}
}

// eachRowVals is eachRowCols with eachRow's header rule — a duplicated
// column name resolves to its LAST occurrence — so converted callers see
// exactly the fields eachRow's map lookup served. It exists because
// eachRow's per-row closure and per-field map hash were the whole cost
// of the service pass over stop_times.
func eachRowVals(open opener, cols []string, fn func(vals []string)) error {
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	r := csv.NewReader(rc)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.ReuseRecord = true
	header, err := r.Read()
	if err != nil {
		return err
	}
	if len(header) > 0 && len(header[0]) > 2 && header[0][0] == 0xEF {
		header[0] = header[0][3:]
	}
	idxs := make([]int, len(cols))
	for j, c := range cols {
		idxs[j] = -1
		for i, h := range header {
			if strings.TrimSpace(h) == c {
				idxs[j] = i // no break: the last duplicate wins, as in eachRow
			}
		}
	}
	vals := make([]string, len(cols))
	for {
		row, err := r.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for j, ix := range idxs {
			if ix < 0 || ix >= len(row) {
				vals[j] = ""
			} else {
				vals[j] = strings.TrimSpace(row[ix])
			}
		}
		fn(vals)
	}
}

func eachRow(open opener, fn func(get func(string) string)) error {
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	r := csv.NewReader(rc)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	header, err := r.Read()
	if err != nil {
		return err
	}
	// strip BOM on first header cell
	if len(header) > 0 && len(header[0]) > 2 && header[0][0] == 0xEF {
		header[0] = header[0][3:]
	}
	idx := map[string]int{}
	for i, h := range header {
		idx[strings.TrimSpace(h)] = i
	}
	for {
		row, err := r.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		fn(func(col string) string {
			i, ok := idx[col]
			if !ok || i >= len(row) {
				return ""
			}
			return strings.TrimSpace(row[i])
		})
	}
}
