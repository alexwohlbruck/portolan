package stages

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/alexwohlbruck/portolan/internal/bundle"
	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
	"github.com/alexwohlbruck/portolan/internal/mode"
)

// dbgRPt reports whether the line passes near the PORTOLAN_DBGR "x,y"
// frame point (debug only). The env is read and parsed once — these
// guards run per edge inside refineEdges.
var dbgR = os.Getenv("PORTOLAN_DBGR")
var dbgRXY = func() geo.Pt {
	var x, y float64
	fmt.Sscanf(dbgR, "%f,%f", &x, &y)
	return geo.Pt{X: x, Y: y}
}()

func dbgRPt(l *geo.Line) bool {
	if dbgR == "" {
		return false
	}
	return l.DistTo(dbgRXY) < 60
}

// SPLIT — owner's steps 2–3. Because MATCH converged co-running routes onto
// identical walks, junctions are exact graph facts: a network node exists
// where the used subgraph branches, where the route set changes, or where a
// gap bridge lands. Everything between contracts into one segment carrying
// its route set. Each segment is then moved onto its physical track-GROUP
// median (owner's law 2) with bundle.Refine, membership scoped by the kiss
// rule (sustained parallelism, never proximity alone), and each junction
// node is placed at the least-squares meet of its corridors' centerlines
// (LESSONS #10).

type splitParams struct {
	JoinTol   float64 // strand chaining tolerance
	MinRefine float64 // edges shorter than this keep raw track geometry
	// MaxRefine skips refinement ABOVE a length too: refinement merges
	// near-parallel member tracks, and its cost is quadratic in edge
	// length. A city edge is tens of km; a continental intercity corridor
	// is thousands (us-intercity's 4,000 km edges peaked past 5 GB and
	// drew the OOM killer). Past this length the corridor is a solo
	// mainline whose bundled strand IS the centerline — nothing to merge.
	MaxRefine float64
	MateMax   float64 // strand counts as corridor mate within this offset
	MateRun   float64 // ...sustained at least this much arc (the kiss rule)
	RayNear   float64 // end-ray window inner inset (skip pinned-end bend)
	RayFar    float64 // end-ray window outer inset
	MeetMax   float64 // max distance a meet may move a node
}

func defaultSplitParams() splitParams {
	return splitParams{
		JoinTol:   1.0,
		MinRefine: dial("split_min_refine", 40),
		MaxRefine: dial("split_max_refine", 250_000),
		MateMax:   dial("split_mate_max", 12),
		MateRun:   dial("split_mate_run", 60),
		RayNear:   15,
		RayFar:    45,
		MeetMax:   25,
	}
}

// Split detects junctions where matched paths intersect or diverge,
// divides the paths into segments at each junction, and assigns each
// segment the set of routes riding it.
// ferryRoutes: route ids of Ferry-class routes (SetFerryRoutes, from the
// pipeline). Ferry edges ride OSM ferry-lane geometry verbatim (no strand
// refinement, no twins) and never merge with rail edges. (Buses never
// reach SPLIT at all — the pipeline emits matched bus paths directly.)
var ferryRoutes map[string]bool

func SetFerryRoutes(m map[string]bool) { ferryRoutes = m }

// patternActs: weekly activity per pattern, keyed route id + "\x1f" +
// base shape id (SetPatternActs, from the pipeline). SPLIT ORs these onto
// the edges each pattern rides, which is what makes per-segment service
// visibility possible. Nil = no service info, edges carry no acts.
var patternActs map[string]gtfs.Mask168

func SetPatternActs(m map[string]gtfs.Mask168) { patternActs = m }

// pathActKey strips the window suffixes: "<shape>#clipN" (bbox clip) and
// "<shape>#excN" (group-window exclusion) pieces are the same service
// pattern as their parent shape.
func pathActKey(pa Path) string {
	sid := pa.Pattern.ShapeID
	if i := strings.Index(sid, "#clip"); i >= 0 {
		sid = sid[:i]
	}
	if i := strings.Index(sid, "#exc"); i >= 0 {
		sid = sid[:i]
	}
	return pa.Pattern.Route.ID + "\x1f" + sid
}

func edgeAll(e *Edge, set map[string]bool) bool {
	if set == nil || len(e.Routes) == 0 {
		return false
	}
	for _, r := range e.Routes {
		if !set[r] {
			return false
		}
	}
	return true
}

// edgeFamily: the merge/refine family — edges only ever merge within one
func edgeFamily(e *Edge) int {
	if edgeAll(e, ferryRoutes) {
		return 1
	}
	return 0
}

// strandRoutes: the services riding each ridden strand, set by Split for
// the refine rounds (serial per run, like the other stage facts).
var strandRoutes map[*geo.Line]map[string]bool

func dbgNet(tag string, net *Network) {
	if os.Getenv("PORTOLAN_DBGNET") == "" {
		return
	}
	var L float64
	for _, e := range net.Edges {
		if len(e.Pts) > 1 {
			L += geo.NewLine(e.Pts).Len()
		}
	}
	knots := 0
	for _, e := range net.Edges {
		for i := 2; i < len(e.Pts); i++ {
			a := e.Pts[i-1].Sub(e.Pts[i-2])
			b := e.Pts[i].Sub(e.Pts[i-1])
			if a.Norm() > 0 && b.Norm() > 0 && a.Unit().Dot(b.Unit()) < 0 {
				knots++
			}
		}
	}
	fmt.Printf("DBGNET %-14s %3d edges %8.0f m %5d knots>90\n", tag, len(net.Edges), L, knots)
}
func Split(paths []Path, tracks []bundle.Track) (*Network, error) {
	setLevelIndex(tracks)
	g := buildTrackGraphCached(tracks)
	p := defaultSplitParams()

	// street-running routes get a gentler finishing sigma in refinement:
	// the metro-tuned Gaussian erodes street corners (mode-scaled kit,
	// same rule as FAIR's smoothing)
	streetRoute := map[string]bool{}
	for _, pa := range paths {
		c := mode.Of(pa.Pattern.Route.Type)
		streetRoute[pa.Pattern.Route.ID] = c == mode.Tram || c == mode.Cable
	}

	// ---- usage: route set per used piece
	pieceRoutes := make([]map[string]bool, len(g.pieces))
	pieceActs := map[int]map[string]gtfs.Mask168{}
	for _, pa := range paths {
		rid := pa.Pattern.Route.ID
		var mask gtfs.Mask168
		haveMask := false
		if patternActs != nil {
			mask, haveMask = patternActs[pathActKey(pa)]
		}
		for _, st := range pa.Steps {
			if st.Piece < 0 {
				continue
			}
			if pieceRoutes[st.Piece] == nil {
				pieceRoutes[st.Piece] = map[string]bool{}
			}
			pieceRoutes[st.Piece][rid] = true
			if haveMask {
				pa := pieceActs[st.Piece]
				if pa == nil {
					pa = map[string]gtfs.Mask168{}
					pieceActs[st.Piece] = pa
				}
				pa[rid] = pa[rid].Or(mask)
			}
		}
	}

	// ---- unified edge list: used pieces + deduped gap bridges
	type uedge struct {
		from, to int
		line     *geo.Line // oriented from→to
		routes   map[string]bool
		acts     map[string]gtfs.Mask168
		gap      bool
		piece    int // -1 for a gap bridge
	}
	var ue []uedge
	for piece, rs := range pieceRoutes {
		if rs == nil {
			continue
		}
		e := g.edges[2*piece]
		ue = append(ue, uedge{e.From, e.To, g.pieces[piece], rs, pieceActs[piece], false, piece})
	}

	// synthetic nodes for gap ends that anchor to no graph node
	nodePos := make([]geo.Pt, len(g.nodes))
	for i, n := range g.nodes {
		nodePos[i] = n.At
	}
	synthOf := func(pt geo.Pt) int {
		for i := len(g.nodes); i < len(nodePos); i++ {
			if nodePos[i].Dist(pt) < 10 {
				return i
			}
		}
		nodePos = append(nodePos, pt)
		return len(nodePos) - 1
	}
	gapDedup := map[[2]int]int{} // normalized node pair → ue index
	for _, pa := range paths {
		rid := pa.Pattern.Route.ID
		var gapMask gtfs.Mask168
		haveGapMask := false
		if patternActs != nil {
			gapMask, haveGapMask = patternActs[pathActKey(pa)]
		}
		for si, st := range pa.Steps {
			if st.Piece >= 0 || st.Gap == nil || st.Gap.Len() < 1 {
				continue
			}
			from, to := -1, -1
			if si > 0 && pa.Steps[si-1].Piece >= 0 {
				pe := g.edges[2*pa.Steps[si-1].Piece]
				from = pe.From
				if !pa.Steps[si-1].Rev {
					from = pe.To
				}
			}
			if si < len(pa.Steps)-1 && pa.Steps[si+1].Piece >= 0 {
				ne := g.edges[2*pa.Steps[si+1].Piece]
				to = ne.To
				if !pa.Steps[si+1].Rev {
					to = ne.From
				}
			}
			if from < 0 {
				from = synthOf(st.Gap.Pts[0])
			}
			if to < 0 {
				to = synthOf(st.Gap.Pts[len(st.Gap.Pts)-1])
			}
			key := [2]int{min(from, to), max(from, to)}
			if ui, ok := gapDedup[key]; ok {
				ue[ui].routes[rid] = true
				if haveGapMask {
					if ue[ui].acts == nil {
						ue[ui].acts = map[string]gtfs.Mask168{}
					}
					ue[ui].acts[rid] = ue[ui].acts[rid].Or(gapMask)
				}
				continue
			}
			gapDedup[key] = len(ue)
			var acts map[string]gtfs.Mask168
			if haveGapMask {
				acts = map[string]gtfs.Mask168{rid: gapMask}
			}
			ue = append(ue, uedge{from, to, st.Gap, map[string]bool{rid: true}, acts, !st.OnTrack, -1})
		}
	}

	// ---- adjacency over the used subgraph
	type incid struct{ edge, other int }
	adj := map[int][]incid{}
	for ei, e := range ue {
		adj[e.from] = append(adj[e.from], incid{ei, e.to})
		adj[e.to] = append(adj[e.to], incid{ei, e.from})
	}
	routeKey := func(rs map[string]bool) string {
		ids := make([]string, 0, len(rs))
		for r := range rs {
			ids = append(ids, r)
		}
		sort.Strings(ids)
		k := ""
		for _, r := range ids {
			k += r + ","
		}
		return k
	}
	// outward tangent of a unified edge standing at one of its nodes
	outward := func(ei, node int) geo.Pt {
		l := ue[ei].line
		win := math.Min(15, l.Len())
		if ue[ei].from == node {
			return l.AtArc(win).Sub(l.Pts[0]).Unit()
		}
		return l.AtArc(l.Len() - win).Sub(l.Pts[len(l.Pts)-1]).Unit()
	}
	isNet := map[int]bool{}
	for n, incs := range adj {
		switch {
		case len(incs) != 2:
			isNet[n] = true
		case ue[incs[0].edge].gap || ue[incs[1].edge].gap:
			isNet[n] = true
		case routeKey(ue[incs[0].edge].routes) != routeKey(ue[incs[1].edge].routes):
			isNet[n] = true
		case outward(incs[0].edge, n).Dot(outward(incs[1].edge, n)) > 0.5:
			// tangent reversal: both branches leave the same way — a fork
			// event (switchback / relay V), never a pass-through; a
			// contracted reversal doubles the centerline over itself
			isNet[n] = true
		}
	}

	// ---- contract degree-2 chains into segments
	net := &Network{}
	nodeIdx := map[int]int{}
	netNode := func(n int) int {
		if i, ok := nodeIdx[n]; ok {
			return i
		}
		net.Nodes = append(net.Nodes, Node{At: nodePos[n]})
		nodeIdx[n] = len(net.Nodes) - 1
		return len(net.Nodes) - 1
	}
	visited := make([]bool, len(ue))
	appendOriented := func(pts []geo.Pt, e uedge, fromNode int) []geo.Pt {
		seg := e.line.Pts
		if e.from != fromNode {
			seg = reversedPts(seg)
		}
		for _, q := range seg {
			if len(pts) > 0 && pts[len(pts)-1].Dist(q) < 1e-9 {
				continue
			}
			pts = append(pts, q)
		}
		return pts
	}
	mergeActs := func(dst, src map[string]gtfs.Mask168) map[string]gtfs.Mask168 {
		if src == nil {
			return dst
		}
		if dst == nil {
			dst = map[string]gtfs.Mask168{}
		}
		for r, m := range src {
			dst[r] = dst[r].Or(m)
		}
		return dst
	}
	walk := func(start int, first incid) {
		if visited[first.edge] {
			return
		}
		var pts []geo.Pt
		e0 := ue[first.edge]
		pts = appendOriented(pts, e0, start)
		visited[first.edge] = true
		// acts are OR'd across the chained pieces: if any part of the edge
		// carries an hour, the edge is lit that hour. Conservative where a
		// short-turn terminal sits mid-edge (no junction to break at) —
		// splitting there changes drawn geometry and stays on the roadmap
		// (docs/DYNAMIC-SERVICE.md).
		var acts map[string]gtfs.Mask168
		acts = mergeActs(acts, e0.acts)
		var pieces []int
		if e0.piece >= 0 {
			pieces = append(pieces, e0.piece)
		}
		curEdge, cur := first.edge, first.other
		for !isNet[cur] {
			incs := adj[cur]
			nx := incs[0]
			if nx.edge == curEdge {
				nx = incs[1]
			}
			if visited[nx.edge] {
				break // safety: malformed ring
			}
			pts = appendOriented(pts, ue[nx.edge], cur)
			visited[nx.edge] = true
			acts = mergeActs(acts, ue[nx.edge].acts)
			if ue[nx.edge].piece >= 0 {
				pieces = append(pieces, ue[nx.edge].piece)
			}
			curEdge, cur = nx.edge, nx.other
		}
		routes := make([]string, 0, len(e0.routes))
		for r := range e0.routes {
			routes = append(routes, r)
		}
		sort.Strings(routes)
		net.Edges = append(net.Edges, Edge{
			From: netNode(start), To: netNode(cur),
			Pts: pts, Routes: routes, Gap: e0.gap, Acts: acts,
			Pieces: unionPieces(nil, pieces),
		})
	}
	var netNodes []int
	for n := range adj {
		if isNet[n] {
			netNodes = append(netNodes, n)
		}
	}
	sort.Ints(netNodes) // determinism
	for _, n := range netNodes {
		for _, inc := range adj[n] {
			walk(n, inc)
		}
	}
	for ei := range ue { // isolated all-degree-2 rings
		if !visited[ei] {
			isNet[ue[ei].from] = true
			walk(ue[ei].from, incid{ei, ue[ei].to})
		}
	}
	for ei, e := range net.Edges {
		net.Nodes[e.From].Adj = append(net.Nodes[e.From].Adj, ei)
		if e.To != e.From {
			net.Nodes[e.To].Adj = append(net.Nodes[e.To].Adj, ei)
		}
	}

	// ---- law 2: move each segment onto its track-group median.
	// Only RIDDEN ways vote: the median settles on the tracks service
	// actually uses. Unridden trackage alongside — turnaround loops (the
	// South Ferry arc dragged the 1 sideways), yard ladders, dead spurs —
	// is steel, not service, and must not pull a centerline.
	usedWays := map[string]bool{}
	wayRoutes := map[string]map[string]bool{}
	for piece, rs := range pieceRoutes {
		if rs != nil {
			w := g.edges[2*piece].Way
			usedWays[w] = true
			if wayRoutes[w] == nil {
				wayRoutes[w] = map[string]bool{}
			}
			for rid := range rs {
				wayRoutes[w][rid] = true
			}
		}
	}
	setWayRouteIndex(wayRoutes)
	// street ways NEVER enter the strand pools: they are drawn road
	// centerlines, not steel. Bus edges skip refinement entirely, tram
	// edges vote through the class-masked edgeGroup — but the street
	// directly above a subway runs dead parallel for kilometres, and a
	// bus-ridden street strand in this pool voted the subway's median
	// through edgeMates (Culver picked up an 8.9% dup the moment NYC
	// buses landed).
	var riddenTracks []bundle.Track
	for _, t := range tracks {
		// TAGGED yard steel never votes even when MATCH rode it (genuine
		// through-running pays the penalty and rides, but a platform track
		// is not a corridor median). Untagged in-region steel that is
		// ridden is the corridor itself passing the yard — it keeps its
		// vote, which is what protects a false-positive region over a
		// ridden trunk.
		if usedWays[t.ID] && wayRailClass[t.ID] != "street" && wayRailClass[t.ID] != "seaway" &&
			!isYardWay(t.ID) {
			riddenTracks = append(riddenTracks, t)
		}
	}
	if len(riddenTracks) == 0 {
		riddenTracks = tracks
	}
	// refinement mates come from RIDDEN-ONLY strands: chaining over all
	// tracks glues turnaround arcs into revenue strands, and a mixed
	// strand keeps the dead trackage voting in the median (the 1 kept
	// getting dragged toward the South Ferry loop through exactly that).
	// Refinement mates are the ridden strands. Route-affinity filtering of
	// mates was tried twice (2026-08-05, per-route chains and per-strand
	// route sets) to fix the Battery-curve contamination; both correctly
	// isolated corridors but ALSO stopped co-located cross-service groups
	// (A/C+G at Hoyt, the DeKalb yellows) from converging onto a shared
	// median, breaking corridor co-merges. The contamination is handled
	// inside Refine instead: one vote per strand per cross-section, so
	// loop limbs and terminal return legs chained into a strand cannot
	// stack votes here.
	// DIRECTIONAL TWINS: MATCH's convergence bonus puts both directions of
	// a route on one track, leaving the paired other-direction rail
	// "unridden" — but the drawn centerline must sit on the PAIR's center
	// (the Lake corridor rode its north rail exactly). A twin is admitted
	// per edge only when it runs parallel within track gauge for nearly
	// the edge's whole length; turnaround arcs and yard ladders never do,
	// so the South Ferry law holds.
	var unriddenTracks []bundle.Track
	for _, t := range tracks {
		// Unridden in-region steel — tagged or not — is exactly the
		// ladder that drowns twin votes; excluding it cannot hurt a
		// ridden trunk by construction (this pool is unridden only).
		if !usedWays[t.ID] && wayRailClass[t.ID] != "street" && wayRailClass[t.ID] != "seaway" &&
			!yardSteel(t.ID) {
			unriddenTracks = append(unriddenTracks, t)
		}
	}
	twinStrands := bundle.Chain(unriddenTracks, p.JoinTol)
	twinLines := make([]*geo.Line, len(twinStrands))
	for i, st := range twinStrands {
		twinLines[i] = st.Line
	}
	tgrid := geo.NewGrid(twinLines, 64)

	strands := bundle.Chain(riddenTracks, p.JoinTol)
	strandLines := make([]*geo.Line, len(strands))
	for i, st := range strands {
		strandLines[i] = st.Line
	}
	sgrid := geo.NewGrid(strandLines, 64)
	// which services ride each strand: refinement lets another line's
	// track vote only as part of this line's own track group
	strandRoutes = make(map[*geo.Line]map[string]bool, len(strands))
	for i, st := range strands {
		rs := map[string]bool{}
		for _, w := range st.Ways {
			for rid := range wayRoutes[w] {
				rs[rid] = true
			}
		}
		strandRoutes[strandLines[i]] = rs
	}
	// tram-family masks for the street-running vote pools: the LOCAL track
	// group a street edge votes must be street-running steel. The Blue
	// Line's North Tryon run sits 10-15 m from a freight mainline for
	// kilometres — inside the street rule's 18 m roadway gauge — and with
	// the freight pair drifting in and out of the vote set the median
	// sawtoothed (13.8 km of ink over a 1.8 km stretch). Class is the
	// signal parallelism can't provide.
	// street steel must also be AT STREET LEVEL: Berlin's Stadtbahn is
	// tagged light_rail, and its viaduct voted the Georgenstraße trams'
	// median from one storey up — class alone cannot tell an S-Bahn on a
	// viaduct from a light-rail street couplet, the level tags can. The
	// test is by elevated LENGTH fraction so a tram strand that crosses
	// one river bridge keeps its whole-corridor vote.
	wayLen := map[string]float64{}
	for _, t := range tracks {
		wayLen[t.ID] = t.Line.Len()
	}
	tramFamily := func(ways []string) bool {
		var tot, elev float64
		for _, w := range ways {
			switch wayRailClass[w] {
			case "tram", "light_rail":
			default:
				return false
			}
			l := wayLen[w]
			tot += l
			if wayLevels[w] != 0 {
				elev += l
			}
		}
		return tot == 0 || elev/tot < 0.5
	}
	strandTram := make([]bool, len(strands))
	for i, st := range strands {
		strandTram[i] = tramFamily(st.Ways)
	}
	twinTram := make([]bool, len(twinStrands))
	for i, st := range twinStrands {
		twinTram[i] = tramFamily(st.Ways)
	}
	rp := bundle.DefaultParams()
	refined := map[refineSig]bool{}
	dbgNet("pre-refine", net)
	refineEdges(net, strandLines, sgrid, strandTram, twinLines, tgrid, twinTram, p, rp, streetRoute, refined)
	dbgNet("refine0", net)

	// ---- law 3: edges sustained-parallel within mate range are ONE visual
	// corridor — cut at the membership bounds and merge (lollipop sticks,
	// stacked cross-color corridors); then settle merged middles on their
	// group medians
	// bundle ↔ refine to a fixpoint: every refinement moves centerlines
	// by meters, which reveals merges the previous pass measured too far
	// apart (the DeKalb fan twins needed three passes). Terminates when a
	// pass merges nothing; capped as a safety bound.
	for i := 0; i < 4; i++ {
		if bundleParallelEdges(net) == 0 {
			break
		}
		dbgNet(fmt.Sprintf("bundle%d", i), net)
		refineEdges(net, strandLines, sgrid, strandTram, twinLines, tgrid, twinTram, p, rp, streetRoute, refined)
	}

	// ---- law 16: fold rings into lollipop sticks. An edge that runs a
	// deep excursion and returns to (nearly) its start — the Bowling
	// Green loop, terminal balloons, relay lassos — is two directional
	// passes of ONE drawn line: fold it in half onto the midpoint of its
	// halves, with the tip as a new terminal node. Apple draws exactly
	// the folded line (the 4/5 around the Battery is a single curve).
	dbgNet("pre-fold", net)
	foldRings(net)
	dbgNet("post-fold", net)
	refineEdges(net, strandLines, sgrid, strandTram, twinLines, tgrid, twinTram, p, rp, streetRoute, refined)
	dropShadowStubs(net)
	dbgNet("post-shadow", net)
	// a gap edge whose ENDPOINTS nearly coincide is not missing track —
	// it is a deviating shape's bulge pinched between two matched anchors
	// (the O'Hare approach, where the GTFS shape leaves the subway for
	// ~100 m). Weld the nodes and drop the gap; chain contraction then
	// fuses the halves into one continuous line on real track.
	for ei := range net.Edges {
		e := &net.Edges[ei]
		if !e.Gap || len(e.Pts) == 0 || e.From == e.To {
			continue
		}
		if net.Nodes[e.From].At.Dist(net.Nodes[e.To].At) > 20 {
			continue
		}
		keep, drop := e.From, e.To
		for j := range net.Edges {
			if net.Edges[j].From == drop {
				net.Edges[j].From = keep
			}
			if net.Edges[j].To == drop {
				net.Edges[j].To = keep
			}
		}
		e.Pts = nil
	}
	// node welds during ring deletion can collapse a small leftover
	// fragment's two endpoints into one node, leaving a self-loop far
	// below renderable balloon size — unreachable by any other sweep.
	{
		kept := net.Edges[:0]
		for _, e := range net.Edges {
			if len(e.Pts) == 0 {
				continue // swept above (healed gaps)
			}
			if e.From == e.To && geo.NewLine(e.Pts).Len() < 250 {
				continue
			}
			kept = append(kept, e)
		}
		net.Edges = kept
	}
	// merge cuts, ring deletion and stub sweeps leave same-route chains
	// hanging on degree-2 nodes — pure furniture that fragments FAIR into
	// redundant transitions (the Bowling Green fork tine). A deg-2 node
	// between identical route sets carries zero information: contract.
	contractChains(net)
	dbgNet("post-contract", net)
	// fragments were median-refined separately, so their joints survive
	// contraction as kinks mid-edge — refine the merged edges as whole
	// strands once more.
	refineEdges(net, strandLines, sgrid, strandTram, twinLines, tgrid, twinTram, p, rp, streetRoute, refined)
	dbgNet("post-refine2", net)
	// ---- junction nodes at the meet of their corridors' centerlines
	for ni := range net.Nodes {
		placeNodeAtMeet(net, ni, p)
	}
	// a stub shorter than the junction cuts that will consume it, strung
	// between two junction nodes, is interior connective tissue (Tower 18
	// crossing legs) — its body can never render, and leaving it splits
	// every turning movement into fragment-hopping transitions. Collapse
	// it to a single node at its midpoint.
	for {
		rebuildAdj(net)
		target := -1
		for ei, e := range net.Edges {
			if e.Gap || len(e.Pts) == 0 || e.From == e.To {
				continue
			}
			if geo.NewLine(e.Pts).Len() >= 60 {
				continue
			}
			if len(net.Nodes[e.From].Adj) < 3 || len(net.Nodes[e.To].Adj) < 3 {
				continue
			}
			target = ei
			break
		}
		if target < 0 {
			break
		}
		e := &net.Edges[target]
		mid := geo.Lerp(e.Pts[0], e.Pts[len(e.Pts)-1], 0.5)
		keep, drop := e.From, e.To
		net.Nodes[keep].At = mid
		for j := range net.Edges {
			if net.Edges[j].From == drop {
				net.Edges[j].From = keep
			}
			if net.Edges[j].To == drop {
				net.Edges[j].To = keep
			}
		}
		var out []Edge
		for j, e2 := range net.Edges {
			if j != target {
				out = append(out, e2)
			}
		}
		net.Edges = out
	}
	// leg welds can turn a remaining short edge into a self-loop on the
	// merged junction node — sweep those, then contract the deg-2
	// same-route joints the collapse exposed.
	{
		kept := net.Edges[:0]
		for _, e := range net.Edges {
			if !e.Gap && e.From == e.To && len(e.Pts) > 0 &&
				geo.NewLine(e.Pts).Len() < 250 {
				continue
			}
			kept = append(kept, e)
		}
		net.Edges = kept
	}
	// direction lenses: a route's two one-way alignments drawn as separate
	// strands read as a phantom second service. Whether the split deserves
	// ink is a SIZE question (owner's rule): twin tube bores hug within
	// ~25-50 m of each other and must merge into one line; structurally
	// separated one-way alignments (the Kennington and White City loops,
	// Croydon's town loop, Heathrow's T4 loop — 120 m to kilometres apart)
	// are real map features and stay. Node-identity pairing keeps branch
	// deltas (Westferry's triangle legs join DIFFERENT node pairs) out of
	// reach. Runs before the closing sequence: the merge leaves deg-2
	// joints for contractChains and seed geometry for the final refine.
	mergeDirectionLenses(net)
	rebuildAdj(net)
	trimEdgeEnds(net)
	contractChains(net)
	// final refinement: edges created or reshaped by late merge/weld/
	// contraction rounds otherwise keep their seed geometry verbatim —
	// the Lake corridor east of Garvey rode its seed's own track (the
	// north rail, 6-decimal identical) instead of the pair's center.
	// Refine moves interior vertices only, so the trimmed ends hold.
	refineEdges(net, strandLines, sgrid, strandTram, twinLines, tgrid, twinTram, p, rp, streetRoute, refined)
	// the junction-leg collapse re-welded nodes to LEG MIDPOINTS,
	// overwriting the earlier least-squares meets — Tower 18's node sat
	// 15 m north of the Lake axis and every corridor tail kinked up to
	// reach it. Re-meet on the final refined centerlines, then re-trim:
	// with the node back on the axes' crossing, each tail's closest
	// approach lands before its weld bend and the bend is cut away —
	// straight centerline endings.
	rebuildAdj(net)
	for ni := range net.Nodes {
		placeNodeAtMeet(net, ni, p)
	}
	trimEdgeEnds(net)
	compactNodes(net)
	// The last line of defense, and an INVARIANT rather than a repair:
	// no edge leaves SPLIT with a fold knot. Refine unfolds its own
	// output, but it is not the only writer of edge geometry — seam
	// blends, node welds, end trims and lens midlines all move vertices
	// after the last refine — and FAIR densifies whatever survives here
	// into drawn ink. Steel never turns 90° at one vertex at these
	// sampling steps; anything that does is an artifact, whoever made it.
	for ei := range net.Edges {
		e := &net.Edges[ei]
		if len(e.Pts) >= 3 {
			e.Pts = geo.Unfold(e.Pts, 90)
		}
	}
	dbgNet("final", net)
	return net, nil
}

// trimEdgeEnds cuts each edge end back to its closest approach to its
// node: welds and meets move nodes but leave edge geometry pointing at
// the OLD endpoints, so tails overshoot or bend toward stale positions
// (the SE Loop corner drew its turn as a dive-and-reverse V through two
// overshoots).
// mergeDirectionLenses collapses same-route edge pairs that connect the
// same two nodes and run within lens gauge of each other into one midline
// edge. The significance bar (mean separation, dial split_lens_merge,
// default 80 m) separates twin bores from real one-way alignments in the
// measured data with a wide margin: London's mergeable pairs sit at
// 23-74 m mean, its structural loops at 120 m+.
func mergeDirectionLenses(net *Network) {
	bar := dial("split_lens_merge", 80)
	routesKey := func(rs []string) string {
		s := append([]string(nil), rs...)
		sort.Strings(s)
		return strings.Join(s, "\x00")
	}
	for {
		rebuildAdj(net)
		merged := false
		for i := 0; i < len(net.Edges) && !merged; i++ {
			a := &net.Edges[i]
			if a.Gap || len(a.Pts) < 2 || a.From == a.To {
				continue
			}
			for j := i + 1; j < len(net.Edges); j++ {
				b := &net.Edges[j]
				if b.Gap || len(b.Pts) < 2 || b.From == b.To {
					continue
				}
				sameWay := a.From == b.From && a.To == b.To
				crossed := a.From == b.To && a.To == b.From
				if !sameWay && !crossed {
					continue
				}
				if routesKey(a.Routes) != routesKey(b.Routes) {
					continue
				}
				la, lb := geo.NewLine(a.Pts), geo.NewLine(b.Pts)
				// lens sides are comparable rides; a loop tail twice its
				// partner is topology, not a direction pair
				if r := la.Len() / math.Max(1, lb.Len()); r < 0.5 || r > 2 {
					continue
				}
				// symmetric mean separation at ~25 m sampling
				sep := func(from, onto *geo.Line) (sum float64, n int) {
					for arc := 0.0; arc <= from.Len(); arc += 25 {
						sum += onto.DistTo(from.AtArc(arc))
						n++
					}
					return
				}
				sab, nab := sep(la, lb)
				sba, nba := sep(lb, la)
				if (sab+sba)/float64(nab+nba) > bar {
					continue
				}
				// midline: average the sides point-for-point by arc fraction
				bp := b.Pts
				if crossed {
					bp = reversedPts(bp)
				}
				lbo := geo.NewLine(bp)
				nPts := int(math.Max(la.Len(), lbo.Len())/10) + 2
				mid := make([]geo.Pt, 0, nPts)
				for k := 0; k < nPts; k++ {
					f := float64(k) / float64(nPts-1)
					pa := la.AtArc(f * la.Len())
					pb := lbo.AtArc(f * lbo.Len())
					mid = append(mid, geo.Lerp(pa, pb, 0.5))
				}
				a.Pts = mid
				a.Tracks += b.Tracks
				a.Pieces = unionPieces(a.Pieces, b.Pieces)
				net.Edges = append(net.Edges[:j], net.Edges[j+1:]...)
				merged = true
				break
			}
		}
		if !merged {
			return
		}
	}
}

func trimEdgeEnds(net *Network) {
	for ei := range net.Edges {
		e := &net.Edges[ei]
		if len(e.Pts) < 2 {
			continue
		}
		l := geo.NewLine(e.Pts)
		for end := 0; end < 2; end++ {
			var node geo.Pt
			if end == 0 {
				node = net.Nodes[e.From].At
			} else {
				node = net.Nodes[e.To].At
			}
			var tip geo.Pt
			if end == 0 {
				tip = e.Pts[0]
			} else {
				tip = e.Pts[len(e.Pts)-1]
			}
			if tip.Dist(node) < 3 {
				continue
			}
			win := math.Min(60, l.Len()/3)
			bestArc, bestD := -1.0, math.Inf(1)
			for arc := 0.0; arc <= win; arc += 2 {
				pos := arc
				if end == 1 {
					pos = l.Len() - arc
				}
				if d := l.AtArc(pos).Dist(node); d < bestD {
					bestD, bestArc = d, pos
				}
			}
			if bestArc < 0 || bestD >= tip.Dist(node)-1 {
				continue
			}
			if end == 0 {
				l = bundle.SubLine(l, bestArc, l.Len())
			} else {
				l = bundle.SubLine(l, 0, bestArc)
			}
			e.Pts = l.Pts
			l = geo.NewLine(e.Pts)
		}
	}
}

// compactNodes drops degree-0 nodes — weld and sweep leftovers that no
// edge references (edges get compacted after every sweep; nodes never
// were, so orphans accumulated at every junction weld). Pure cleanup:
// they are invisible to drawing but clutter the network and the debug
// node layer (Tower 18 showed four "junctions" — one real, three
// orphans).
func compactNodes(net *Network) {
	used := make([]bool, len(net.Nodes))
	for _, e := range net.Edges {
		used[e.From] = true
		used[e.To] = true
	}
	remap := make([]int, len(net.Nodes))
	var kept []Node
	for i, nd := range net.Nodes {
		if used[i] {
			remap[i] = len(kept)
			kept = append(kept, nd)
		} else {
			remap[i] = -1
		}
	}
	for ei := range net.Edges {
		net.Edges[ei].From = remap[net.Edges[ei].From]
		net.Edges[ei].To = remap[net.Edges[ei].To]
	}
	net.Nodes = kept
	rebuildAdj(net)
}

// dropShadowStubs removes dangling slivers that duplicate coverage: a
// deg-1 fragment lying entirely alongside another edge that carries a
// superset of its routes is fold/relay residue (the Bowling Green ring
// fold leaves approach slivers shadowing the folded curve), never a real
// terminus — a true terminal stub has no superset twin beside it.

// blendSeam smooths vertices within radius (m of arc) of the seam between
// pts[:seam] and pts[seam:] by iterated neighbor averaging; vertices
// outside the window are pinned.
func blendSeam(pts []geo.Pt, seam int, radius float64) {
	if os.Getenv("PORTOLAN_NOBLEND") != "" {
		return
	}
	if seam <= 0 || seam >= len(pts) {
		return
	}
	arc := make([]float64, len(pts))
	for i := 1; i < len(pts); i++ {
		arc[i] = arc[i-1] + pts[i].Dist(pts[i-1])
	}
	sa := arc[seam]
	lo, hi := seam, seam
	for lo > 1 && sa-arc[lo-1] < radius {
		lo--
	}
	for hi < len(pts)-2 && arc[hi+1]-sa < radius {
		hi++
	}
	for round := 0; round < 12; round++ {
		for i := lo; i <= hi; i++ {
			mid := geo.Lerp(pts[i-1], pts[i+1], 0.5)
			pts[i] = geo.Lerp(pts[i], mid, 0.5)
		}
	}
}

func contractChains(net *Network) {
	sameSet := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		m := map[string]bool{}
		for _, r := range a {
			m[r] = true
		}
		for _, r := range b {
			if !m[r] {
				return false
			}
		}
		return true
	}
	for {
		rebuildAdj(net)
		target := -1
		for ni := range net.Nodes {
			adj := net.Nodes[ni].Adj
			if len(adj) != 2 || adj[0] == adj[1] {
				continue
			}
			a, b := &net.Edges[adj[0]], &net.Edges[adj[1]]
			if a.Gap || b.Gap || !sameSet(a.Routes, b.Routes) {
				continue
			}
			// keep genuine reversal events (relay V) as nodes
			la, lb := geo.NewLine(a.Pts), geo.NewLine(b.Pts)
			ta := outwardTangent(la, a.From == ni)
			tb := outwardTangent(lb, b.From == ni)
			if ta.Dot(tb) > 0.5 {
				continue
			}
			target = ni
			break
		}
		if target < 0 {
			break
		}
		adj := net.Nodes[target].Adj
		ea, eb := adj[0], adj[1]
		a, b := net.Edges[ea], net.Edges[eb]
		// orient a INTO the node, b OUT of it
		ap := a.Pts
		if a.From == target {
			ap = reversedPts(ap)
		}
		bp := b.Pts
		if b.To == target {
			bp = reversedPts(bp)
		}
		// both halves can OVERSHOOT into the junction region their weld
		// deleted; concatenating the raw tails folds the polyline back on
		// itself (the NE Loop corner drew a 12 m retrace scribble). Join
		// at the closest-approach pair of the two tail regions instead.
		ai, bj := len(ap)-1, 0
		bestD := math.Inf(1)
		aArc, bArc := 0.0, 0.0
		for i := len(ap) - 1; i > 0; i-- {
			if i < len(ap)-1 {
				aArc += ap[i].Dist(ap[i+1])
			}
			if aArc > 40 {
				break
			}
			bArc = 0
			for j := 0; j < len(bp)-1; j++ {
				if j > 0 {
					bArc += bp[j].Dist(bp[j-1])
				}
				if bArc > 40 {
					break
				}
				if d := ap[i].Dist(bp[j]); d < bestD {
					bestD, ai, bj = d, i, j
				}
			}
		}
		pts := append(append([]geo.Pt{}, ap[:ai+1]...), bp[bj:]...)
		// the halves were shaped independently (separate refinement mates,
		// cut adjustments), so the joint carries a heading/alignment jump
		// that survives downstream smoothing as a visible kink — ease the
		// seam neighborhood locally, leaving the rest of both halves
		// untouched.
		blendSeam(pts, ai+1, 35)
		from := a.From
		if a.From == target {
			from = a.To
		}
		to := b.To
		if b.To == target {
			to = b.From
		}
		merged := Edge{From: from, To: to, Pts: pts, Routes: a.Routes,
			Tracks: max(a.Tracks, b.Tracks), Acts: mergeActMaps(a.Acts, b.Acts),
			Pieces: unionPieces(a.Pieces, b.Pieces)}
		var out []Edge
		for ei, e := range net.Edges {
			if ei != ea && ei != eb {
				out = append(out, e)
			}
		}
		net.Edges = append(out, merged)
	}
	rebuildAdj(net)
}

// outwardTangent: unit direction leaving the given end of a line.
func outwardTangent(l *geo.Line, atStart bool) geo.Pt {
	win := math.Min(15, l.Len())
	if atStart {
		return l.AtArc(win).Sub(l.Pts[0]).Unit()
	}
	return l.AtArc(l.Len() - win).Sub(l.Pts[len(l.Pts)-1]).Unit()
}

func dropShadowStubs(net *Network) {
	for {
		rebuildAdj(net)
		drop := -1
		for ei, e := range net.Edges {
			if e.Gap || len(e.Pts) < 2 {
				continue
			}
			l := geo.NewLine(e.Pts)
			if l.Len() > 260 {
				continue
			}
			if len(net.Nodes[e.From].Adj) > 1 && len(net.Nodes[e.To].Adj) > 1 {
				continue // not dangling
			}
			for oj, o := range net.Edges {
				if oj == ei || o.Gap || len(o.Pts) < 2 {
					continue
				}
				if !routesSuperset(o.Routes, e.Routes) {
					continue
				}
				ol := geo.NewLine(o.Pts)
				far := 0.0
				for _, q := range l.Resample(10) {
					if d := ol.DistTo(q); d > far {
						far = d
					}
				}
				if far <= 40 {
					drop = ei
					net.Edges[oj].Pieces = unionPieces(o.Pieces, e.Pieces)
					break
				}
			}
			if drop >= 0 {
				break
			}
		}
		if drop < 0 {
			break
		}
		net.Edges = append(net.Edges[:drop], net.Edges[drop+1:]...)
	}
	rebuildAdj(net)
}

func routesSuperset(sup, sub []string) bool {
	m := map[string]bool{}
	for _, r := range sup {
		m[r] = true
	}
	for _, r := range sub {
		if !m[r] {
			return false
		}
	}
	return true
}

func foldRings(net *Network) {
	for ei := range net.Edges {
		e := &net.Edges[ei]
		if e.Gap || len(e.Pts) < 5 {
			continue
		}
		l := geo.NewLine(e.Pts)
		if l.Len() < 250 || l.Len() > 1600 {
			continue
		}
		if e.Pts[0].Dist(e.Pts[len(e.Pts)-1]) > 45 {
			continue
		}
		// a ring whose services are all carried by the OTHER edges at
		// its throat adds no service at all — it is turnaround trackage
		// (owner's law: relay loops never render). Drop it. Only rings
		// that carry something unique fold into a lollipop stick.
		rebuildAdj(net)
		carried := map[string]bool{}
		for _, ni := range []int{e.From, e.To} {
			for _, oj := range net.Nodes[ni].Adj {
				if oj == ei {
					continue
				}
				for _, r := range net.Edges[oj].Routes {
					carried[r] = true
				}
			}
		}
		covered := true
		for _, r := range e.Routes {
			if !carried[r] {
				covered = false
				break
			}
		}
		if covered {
			near, drop := e.From, e.To
			if near != drop {
				for j := range net.Edges {
					if net.Edges[j].From == drop {
						net.Edges[j].From = near
					}
					if net.Edges[j].To == drop {
						net.Edges[j].To = near
					}
				}
			}
			e.Pts = nil // mark dead; swept below
			continue
		}
		// tip = farthest point from the throat
		throat := geo.Lerp(e.Pts[0], e.Pts[len(e.Pts)-1], 0.5)
		farArc, farD := 0.0, 0.0
		for _, q := range l.Resample(8) {
			if d := q.Dist(throat); d > farD {
				farD = d
				a, _ := l.ProjectArc(q)
				farArc = a
			}
		}
		if farD < 80 {
			continue
		}
		h1 := bundle.SubLine(l, 0, farArc)
		h2 := bundle.SubLine(l, farArc, l.Len())
		// walk both halves tip-ward by arc fraction, midpointing
		n := int(math.Max(8, h1.Len()/8))
		stick := make([]geo.Pt, 0, n+1)
		for i := 0; i <= n; i++ {
			t := float64(i) / float64(n)
			p1 := h1.AtArc(t * h1.Len())
			p2 := h2.AtArc((1 - t) * h2.Len())
			stick = append(stick, geo.Lerp(p1, p2, 0.5))
		}
		// weld the far node into the near one, re-point the edge at a new
		// tip node
		near, drop := e.From, e.To
		if near != drop {
			for j := range net.Edges {
				if net.Edges[j].From == drop {
					net.Edges[j].From = near
				}
				if net.Edges[j].To == drop {
					net.Edges[j].To = near
				}
			}
		}
		net.Nodes = append(net.Nodes, Node{At: stick[len(stick)-1]})
		e.From = near
		e.To = len(net.Nodes) - 1
		e.Pts = stick
	}
	var kept []Edge
	for _, e := range net.Edges {
		if len(e.Pts) >= 2 {
			kept = append(kept, e)
		}
	}
	net.Edges = kept
	rebuildAdj(net)
}

type refineSig struct {
	n         int
	p0, pm, p1 geo.Pt
	routes    string
	freeStart bool
	freeEnd   bool
}

func edgeRefineSig(e *Edge, freeStart, freeEnd bool) refineSig {
	n := len(e.Pts)
	return refineSig{
		n:         n,
		p0:        e.Pts[0],
		pm:        e.Pts[n/2],
		p1:        e.Pts[n-1],
		routes:    strings.Join(e.Routes, ","),
		freeStart: freeStart,
		freeEnd:   freeEnd,
	}
}

func refineEdges(net *Network, strandLines []*geo.Line, sgrid *geo.Grid,
	strandTram []bool, twinLines []*geo.Line, tgrid *geo.Grid, twinTram []bool,
	p splitParams, rp bundle.Params, streetRoute map[string]bool,
	refined map[refineSig]bool) {
	if os.Getenv("PORTOLAN_NOREFINE") != "" {
		return
	}
	// a street-running edge keeps its corners: FinishSigma erosion scales
	// with sigma^2, so 2.5 m is ~0.1 m of apex pull where the metro sigma
	// took 6 m off the Atlanta streetcar's Park Place corner
	rpStreet := rp
	rpStreet.FinishSigma = 2.5
	rpStreet.SwitchTolerant = true
	// node degree straight from the edge list — Adj can be stale between
	// the rebuildAdj calls that bracket the refine rounds
	deg := map[int]int{}
	for _, e := range net.Edges {
		if e.From == e.To {
			deg[e.From] += 2
			continue
		}
		deg[e.From]++
		deg[e.To]++
	}

	var wg sync.WaitGroup
	var refMu sync.Mutex
	var newSigs []refineSig
	// GOMAXPROCS, not NumCPU: each in-flight refinement holds working
	// buffers proportional to its edge's LENGTH, and a continental region
	// (us-intercity: 4,000 km edges) at NumCPU concurrency peaked past
	// 6 GB and drew the OOM killer. Capping admission caps peak memory;
	// GOMAXPROCS=4 is the lever on a loaded machine.
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i := range net.Edges {
		e := &net.Edges[i]
		if e.Gap || len(e.Pts) < 3 {
			continue
		}
		if edgeFamily(e) != 0 {
			continue // seaway ways are already the drawn centerline
		}
		if l := geo.NewLine(e.Pts).Len(); l < p.MinRefine || l > p.MaxRefine {
			continue
		}
		// a RING never refines. Refinement votes per cross-section, and a
		// closed circulator (the Detroit People Mover, the St. Charles
		// terminal loop) IS its own strand coming back: wherever the loop
		// passes near itself the vote can land on the return pass, and
		// each round drags the line toward it — two rounds ate 3.5 of the
		// DPM's 4.6 km and left a pretzel. The matched walk already lies
		// on the steel; a ring keeps it.
		if e.From == e.To || e.Pts[0].Dist(e.Pts[len(e.Pts)-1]) < 60 {
			continue
		}
		freeStart := deg[e.From] == 1
		freeEnd := deg[e.To] == 1
		if refined != nil && refined[edgeRefineSig(e, freeStart, freeEnd)] {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(e *Edge, freeStart, freeEnd bool) {
			defer func() { <-sem; wg.Done() }()
			erp := rp
			street := len(e.Routes) > 0
			for _, r := range e.Routes {
				if !streetRoute[r] {
					street = false
					break
				}
			}
			if street {
				erp = rpStreet
			}
			// a TERMINUS end is not a junction commitment — pinned, it
			// dragged the group-centered line back onto the one ridden
			// rail over its final blocks (the Gold at Sunnyside). Freed,
			// the correction extends to the tip and the node follows.
			erp.FreeStart = freeStart
			erp.FreeEnd = freeEnd
			cl := geo.NewLine(e.Pts)
			var members []*geo.Line
			for round := 0; round < 2; round++ {
				if street {
					// street edges vote the whole LOCAL track group: every
					// strand near the corridor, ridden or not. Which rail a
					// pattern happened to ride is bookkeeping, not geometry
					// — edge-level membership gave the median regime
					// boundaries at every crossover swap, and each boundary
					// drew an S on straight track. Refine's per-crossing
					// guards (parallelism, persistence, switch-drift) vet
					// every vote locally instead.
					members = edgeGroup(cl, strandLines, sgrid, strandTram,
						twinLines, tgrid, twinTram)
				} else {
					members = edgeMates(cl, strandLines, sgrid, p)
					// A mate is steel beside the line, whoever rides it —
					// that is what lets co-located services settle on one
					// median and bundle (A/C beside G, the DeKalb yellows;
					// dropping other routes' strands outright broke
					// exactly that, twice). So other services' strands
					// stay in, marked: Refine holds them to the full
					// through-member bar, where the line's own steel may
					// also qualify on a sustained run.
					foreign := map[*geo.Line]bool{}
					for _, m := range members {
						own := false
						for _, r := range e.Routes {
							if strandRoutes[m][r] {
								own = true
								break
							}
						}
						if !own {
							foreign[m] = true
						}
					}
					erp.Foreign = foreign
				}
				if len(members) == 0 {
					break
				}
				if !street {
					members = append(members, edgeTwins(cl, twinLines, tgrid, street)...)
				}
				cl = bundle.Refine(cl, members, erp)
			}
			if dbgR != "" && dbgRPt(cl) {
				mid := cl.AtArc(cl.Len() / 2)
				fmt.Printf("REFINE3 edge routes=%v members=%d\n", e.Routes, len(members))
				for mi, m := range members {
					fmt.Printf("  member %d: DistTo(mid)=%.1f len=%.0f\n", mi, m.DistTo(mid), m.Len())
				}
			}
			e.Pts = cl.Pts
			e.Tracks = trackCount(cl, members, erp)
			if erp.FreeStart {
				net.Nodes[e.From].At = cl.Pts[0]
			}
			if erp.FreeEnd {
				net.Nodes[e.To].At = cl.Pts[len(cl.Pts)-1]
			}
			if refined != nil && len(e.Pts) >= 3 {
				sig := edgeRefineSig(e, freeStart, freeEnd)
				refMu.Lock()
				newSigs = append(newSigs, sig)
				refMu.Unlock()
			}
		}(e, freeStart, freeEnd)
	}
	wg.Wait()
	for _, sig := range newSigs {
		refined[sig] = true
	}
}

// edgeTwins finds unridden DIRECTIONAL TWINS of a centerline: strands
// running parallel within track-pair gauge for nearly the edge's whole
// length. MATCH converges both directions of a route onto one track, so
// the paired rail is unridden steel — but the drawn line must sit on
// the pair's center. Turnaround arcs and yard ladders parallel an edge
// only briefly and never qualify (the South Ferry law holds).
// edgeGroup collects every strand — ridden or unridden — that touches the
// corridor (≥36 m of it within roadway gauge). Deliberately permissive:
// vetting is LOCAL, per cross-section, inside Refine.
func edgeGroup(cl *geo.Line, strandLines []*geo.Line, sgrid *geo.Grid,
	strandTram []bool, twinLines []*geo.Line, tgrid *geo.Grid,
	twinTram []bool) []*geo.Line {
	const ds = 12.0
	gauge := dial("split_twin_max", 18)
	samples := cl.Resample(ds)
	pick := func(lines []*geo.Line, grid *geo.Grid, tram []bool) []*geo.Line {
		counts := map[int]int{}
		for _, q := range samples {
			grid.Near(q, gauge, func(si int) {
				if tram[si] && lines[si].Within(q, gauge) {
					counts[si]++
				}
			})
		}
		var out []*geo.Line
		for si, c := range counts {
			if c >= 3 {
				out = append(out, lines[si])
			}
		}
		return out
	}
	return append(pick(strandLines, sgrid, strandTram), pick(twinLines, tgrid, twinTram)...)
}

func edgeTwins(cl *geo.Line, twinLines []*geo.Line, tgrid *geo.Grid, street bool) []*geo.Line {
	const ds = 12.0
	// gauge admits the whole TRACK GROUP, not just the adjacent bore: a
	// street-running one-way pair straddles the roadway ~9-12 m apart
	// (Charlotte Gold at Hawthorne Lane), and the drawn line belongs in
	// the middle of the group whatever its track count. Membership is a
	// sustained parallel RUN (the kiss rule, as in edgeMates) rather than
	// 80% of the whole edge — a 6 km edge with a pair along one street
	// section could never twin under the whole-edge rule. Turnaround arcs
	// and switch ladders still drop out: they cannot hold the gauge for a
	// run, and Refine's own per-pass persistence probes guard each
	// crossing after membership.
	twinMax := dial("split_twin_max", 18)
	if !street {
		// metro keeps the production-tuned twin rule: adjacent-bore gauge,
		// whole-edge parallelism. The wide run-based rule centered street
		// pairs but captured unridden mainlines alongside subway corridors
		// (NYC dup 34.8→47.8, five new spikes) — widening it for
		// grade-separated modes is its own tuning session.
		twinMax = 6.0
	}
	samples := cl.Resample(ds)
	runs := map[int]int{}
	bests := map[int]int{}  // longest consecutive run (street rule)
	counts := map[int]int{} // total in-gauge samples (tuned metro rule)
	// GAUGE-STABLE twinning, for metro pairs wider than the adjacent-bore
	// constant. Chicago's Dearborn subway runs its two tracks 6.8 m apart
	// — 0.8 m outside the 6.0 m gate — so the second track was never a
	// twin, never a member, and every cross-section saw ONE crossing at
	// offset 0: the drawn line sat exactly on one rail for the whole
	// corridor. Widening the constant is what the note above warns
	// against (it swept in unridden mainlines running beside subways), so
	// widen the SEARCH and qualify on behaviour instead: a directional
	// twin holds its gauge, a neighbouring corridor's gap drifts. Accept
	// only a long run that holds the spacing inside a 1.0 m band — a
	// directional twin keeps gauge to well under a metre, and looser
	// bands let a throat or a neighbouring corridor in and kinked the
	// median (NYC jaggedness 45 deg at a 2.5 m band).
	//
	// The band is judged over a SLIDING window of the run, not from the
	// run's first sample. Anchored at the start, one bad opening poisoned
	// the strand for good: a run begins wherever the twin first comes
	// within reach, which is a station throat or — on the second round —
	// the ramp where the centerline eases off the rail onto the pair's
	// center, and from there on lo/hi could only widen. The BMT Broadway
	// pair through lower Manhattan passed round one, was centered, and
	// failed round two on its own ramp; the drawn line went back onto one
	// rail, 5 m off the pair, from City Hall to Whitehall. Which runs got
	// a clean start depended on where OSM happened to cut its ways.
	const stabWide, stabRun, stabBand = 12.0, 600.0, 1.0
	type stab struct {
		d []float64 // gap at each sample of the current unbroken run
	}
	stabN := int(math.Ceil(stabRun / ds))
	cur := map[int]*stab{}
	stable := map[int]bool{}
	here := map[int]bool{}
	seen := map[int]bool{}
	type candHit struct {
		si int
		d  float64
	}
	var hits []candHit
	for _, q := range samples {
		clear(here)
		if !street {
			clear(seen)
			hits = hits[:0]
			tgrid.NearProject(q, stabWide, nil, func(si int, _, d float64) {
				if d < stabWide {
					hits = append(hits, candHit{si, d})
					if d < twinMax {
						here[si] = true
					}
				}
			})
			if yardIx.InYard(q) || len(hits) > 1 {
				clear(cur)
			} else if len(hits) == 1 {
				h := hits[0]
				seen[h.si] = true
				s := cur[h.si]
				if s == nil {
					s = &stab{}
					cur[h.si] = s
				}
				s.d = append(s.d, h.d)
				if !stable[h.si] && len(s.d) >= stabN {
					lo, hi := h.d, h.d
					for _, v := range s.d[len(s.d)-stabN:] {
						lo, hi = math.Min(lo, v), math.Max(hi, v)
					}
					if hi-lo <= stabBand {
						stable[h.si] = true
					}
				}
			}
			for si := range cur {
				if !seen[si] {
					delete(cur, si)
				}
			}
		} else {
			tgrid.Near(q, twinMax, func(si int) {
				if twinLines[si].Within(q, twinMax) {
					here[si] = true
				}
			})
		}
		for si := range runs {
			if !here[si] {
				delete(runs, si)
			}
		}
		for si := range here {
			counts[si]++
			runs[si]++
			if runs[si] > bests[si] {
				bests[si] = runs[si]
			}
		}
	}
	if dbgR != "" && dbgRPt(cl) {
		fmt.Printf("TWIN3 street=%v gauge=%.0f samples=%d cands=%d\n", street, twinMax, len(samples), len(bests))
		for si, b := range bests {
			fmt.Printf("  twin cand len=%.0f bestRun=%d count=%d\n", twinLines[si].Len(), b, counts[si])
		}
	}
	var out []*geo.Line
	if !street {
		need := int(0.8 * float64(len(samples)))
		if need < 3 {
			need = 3
		}
		added := map[int]bool{}
		for si, c := range counts {
			if c >= need {
				out = append(out, twinLines[si])
				added[si] = true
			}
		}
		// a gauge-stable twin is never inside twinMax, so it has no entry
		// in counts at all — take the union, not the counts loop
		sis := make([]int, 0, len(stable))
		for si := range stable {
			sis = append(sis, si)
		}
		sort.Ints(sis) // deterministic member order
		for _, si := range sis {
			if !added[si] {
				out = append(out, twinLines[si])
			}
		}
		return out
	}
	need := 8 // ~96 m of sustained parallelism
	if n := int(0.8 * float64(len(samples))); n < need && n >= 3 {
		need = n // short edges: whole-edge criterion
	}
	for si, b := range bests {
		if b >= need {
			out = append(out, twinLines[si])
		}
	}
	return out
}

// edgeMates finds the strands that form this segment's physical track group:
// sustained parallelism within MateMax for at least MateRun of arc (LESSONS
// #5 — the kiss rule; proximity alone never bundles).
// Only RIDDEN strands vote in the median — unridden trackage alongside
// (the South Ferry turnaround arc, yard ladders) is steel, not service.
func edgeMates(cl *geo.Line, strandLines []*geo.Line,
	sgrid *geo.Grid, p splitParams) []*geo.Line {

	const ds = 12.0
	samples := cl.Resample(ds)
	runs := map[int]int{}  // strand → current consecutive run
	bests := map[int]int{} // strand → best run
	here := map[int]bool{}
	for _, q := range samples {
		clear(here)
		sgrid.Near(q, p.MateMax, func(si int) { here[si] = true })
		for si := range runs {
			if !here[si] {
				delete(runs, si)
			}
		}
		for si := range here {
			runs[si]++
			if runs[si] > bests[si] {
				bests[si] = runs[si]
			}
		}
	}
	need := int(math.Min(p.MateRun, 0.8*cl.Len()) / ds)
	if need < 2 {
		need = 2
	}
	var out []*geo.Line
	for si, b := range bests {
		if b < need {
			continue
		}
		out = append(out, strandLines[si])
	}
	return out
}

// trackCount estimates the physical strand count of the group (median over a
// few cross-sections). A probe inside a yard region measures the yard, not
// the corridor — the published count inherited ladder widths on every edge
// that merely passed one — so in-region probes stand down unless the edge
// genuinely lives in the yard (then they are all it has).
func trackCount(cl *geo.Line, members []*geo.Line, rp bundle.Params) int {
	if len(members) == 0 {
		return 1
	}
	var counts, all []int
	for _, f := range []float64{0.3, 0.5, 0.7} {
		at := cl.Len() * f
		q := cl.AtArc(at)
		tan := cl.TangentAtArc(at, 15)
		var offs []float64
		for _, m := range members {
			for _, c := range m.CrossSection(q, tan, rp.Reach) {
				if c.Parallel >= rp.MinParallel {
					offs = append(offs, c.Offset)
				}
			}
		}
		n := len(bundle.Strands(offs, rp.StrandGap))
		all = append(all, n)
		if !yardIx.InYard(q) {
			counts = append(counts, n)
		}
	}
	if len(counts) == 0 {
		counts = all
	}
	sort.Ints(counts)
	return counts[len(counts)/2]
}

// placeNodeAtMeet solves the least-squares meet of the end rays of the
// node's incident refined centerlines. Rays sample an interior window so the
// pinned-end bend from refinement doesn't own the tangent. Degenerate or
// far-flung solutions keep the physical switch position.
func placeNodeAtMeet(net *Network, ni int, p splitParams) {
	n := &net.Nodes[ni]
	var sumM [2][2]float64
	var sumB [2]float64
	rays := 0
	for _, ei := range n.Adj {
		e := net.Edges[ei]
		if e.Gap {
			continue
		}
		cl := geo.NewLine(e.Pts)
		if cl.Len() < p.RayFar+10 {
			continue
		}
		var a, b geo.Pt
		if e.To == ni {
			a, b = cl.AtArc(cl.Len()-p.RayFar), cl.AtArc(cl.Len()-p.RayNear)
		} else {
			a, b = cl.AtArc(p.RayFar), cl.AtArc(p.RayNear)
		}
		d := b.Sub(a).Unit()
		// (I - ddᵀ) accumulates the perpendicular projector of the ray
		m00, m01, m11 := 1-d.X*d.X, -d.X*d.Y, 1-d.Y*d.Y
		sumM[0][0] += m00
		sumM[0][1] += m01
		sumM[1][0] += m01
		sumM[1][1] += m11
		sumB[0] += m00*b.X + m01*b.Y
		sumB[1] += m01*b.X + m11*b.Y
		rays++
	}
	if rays < 2 {
		return
	}
	det := sumM[0][0]*sumM[1][1] - sumM[0][1]*sumM[1][0]
	if math.Abs(det) < 1e-3 {
		return
	}
	x := geo.Pt{
		X: (sumB[0]*sumM[1][1] - sumB[1]*sumM[0][1]) / det,
		Y: (sumM[0][0]*sumB[1] - sumM[1][0]*sumB[0]) / det,
	}
	if x.Dist(n.At) > p.MeetMax {
		return
	}
	n.At = x
}

// mergeActMaps unions two edges' per-route activity — used wherever two
// edges become one (degree-2 heal, parallel merge).
func mergeActMaps(a, b map[string]gtfs.Mask168) map[string]gtfs.Mask168 {
	if a == nil && b == nil {
		return nil
	}
	out := map[string]gtfs.Mask168{}
	for r, m := range a {
		out[r] = out[r].Or(m)
	}
	for r, m := range b {
		out[r] = out[r].Or(m)
	}
	return out
}

// unionPieces returns the sorted, deduplicated union of a and b as a new
// slice; neither input is modified.
func unionPieces(a, b []int) []int {
	out := make([]int, 0, len(a)+len(b))
	out = append(append(out, a...), b...)
	sort.Ints(out)
	return slices.Compact(out)
}
