package stages

import (
	"container/heap"
	"math"
	"os"
	"runtime"
	"sort"
	"sync"

	"github.com/alexwohlbruck/portolan/internal/bundle"
	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
	"github.com/alexwohlbruck/portolan/internal/mode"
)

// MATCH — owner's step 1. Each GTFS pattern becomes a continuous walk over
// the welded track graph (Law 1: never broken). A Viterbi DP chooses the
// walk: emission = shape deviation + heading agreement, transitions exist
// only along graph connectivity (no jumping), turns are penalized so weaving
// across switch ladders loses to staying on one track, and pieces already
// ridden by earlier-matched patterns earn a discount so co-running routes
// converge onto identical geometry. Where the shape finds no track at all,
// a GAP state bridges with shape geometry (OSM is incomplete — LESSONS #8).

type matchParams struct {
	SampleDs float64 // shape sample spacing
	// MaxSamples caps samples per pattern by widening the spacing on long
	// shapes: memory for the emission and DP tables is linear in samples,
	// and at 20 m a 3,900 km intercity pattern is 195k samples — gigabytes
	// of map cells for one train. Patterns under MaxSamples×SampleDs
	// (400 km at the defaults: every city pattern) are untouched.
	MaxSamples int
	Reach      float64 // candidate piece radius
	MaxCand    int     // candidate pieces per sample
	WHead      float64 // weight of (1 - cos heading agreement)
	WTurn      float64 // per-degree turn penalty inside transition walks
	WWalk      float64 // per-meter penalty on intermediate walk length
	WHop       float64 // flat penalty per intermediate edge
	UTurnPen   float64 // reversing onto the same piece mid-walk
	BonusRoute float64 // discount on pieces used by the SAME route
	BonusColor float64 // ...by another route of the same color
	BonusOther float64 // ...by any other route
	GapCost    float64 // emission of the GAP state (m-equivalent)
	GapFree    float64 // GAP exists only where no usable track is this close
	GapSwitch  float64 // cost to enter/leave GAP
	MaxWalk    float64 // cap on intermediate walk length
	YardEmit   float64 // committing a sample onto tagged yard steel
	// Distrust: the off-network arc fraction past which a shape stops
	// being the matcher's ground truth. Gap bridging (LESSONS #8) rests on
	// the premise that the shape is honest and OSM is locally incomplete;
	// a shape off the network for a THIRD of its length inverts that
	// premise — the track exists and the shape lies (the Gold Runner's
	// road-traced Bakersfield–Sacramento shape: 67% of its arc has no
	// rail within reach, while its reverse twin rides the BNSF within
	// 40 m). Honest shapes measure ≤5% even when OSM drops whole branches.
	Distrust float64
}

// barredGap keeps the DP solvable where the gap gate closes but the graph is
// genuinely impassable — a huge, non-competitive escape hatch.
const barredGap = 1e7

func defaultMatchParams() matchParams {
	return matchParams{
		SampleDs:   20,
		MaxSamples: int(dial("match_max_samples", 20_000)),
		Reach:      dial("match_reach", 90),
		MaxCand:    int(dial("match_cands", 14)),
		WHead:      dial("match_w_head", 35),
		WTurn:      dial("match_w_turn", 0.8),
		WWalk:      0.3,
		WHop:       2.0,
		UTurnPen:   150,
		// affinity-scaled convergence (owner's rule 1.1): a route's own
		// directions MUST land on one track even across a wide 4-track
		// viaduct (25), same-color services bundle at ~18, and unrelated
		// routes only within 12 — below kiss distance, so the first
		// pattern of a distinct line never lands on its neighbor's track
		BonusRoute: dial("match_bonus_route", 25),
		BonusColor: dial("match_bonus_color", 18),
		BonusOther: dial("match_bonus_other", 12),
		// GapCost > the worst legitimate shape chord (Fresh Pond: 64 m off
		// its own track) so a present track always beats bridging; the gate
		// (GapFree) makes GAP unrepresentable where usable track exists —
		// shapes bridge gaps ONLY (LESSONS #8), never arbitrage a jump
		GapCost:   dial("match_gap_cost", 75),
		GapFree:   dial("match_gap_free", 45),
		GapSwitch: 40,
		MaxWalk:   dial("match_max_walk", 350),
		// YardEmit: committing a SAMPLE onto tagged yard steel. Outside
		// the confidence weight like classPen — a hard fact about the
		// steel. It dominates the adjacent-track advantage (w·Δd + bonus
		// ≤ ~45), so a sample beside both yard and running steel always
		// commits to the running track; where yard steel is the ONLY
		// steel it still beats GapCost=75 per sample and the DP rides it.
		YardEmit: dial("match_yard_emit", 60),
		Distrust: dial("match_shape_distrust", 0.33),
	}
}

const gapState = -1

// dbgMatch gates match-stage diagnostics (PORTOLAN_DBGM=1).
var dbgMatch = os.Getenv("PORTOLAN_DBGM") != ""
var dbgMatch2 = os.Getenv("PORTOLAN_DBGM2")

// crossoverWays: ways tagged service=crossover. Crossovers are kept in the
// graph for CONNECTIVITY (dropping them severed the bridge→Broadway link),
// but riding one is an exceptional movement, not service routing — without
// a cost, a sparse shape chord that happens to lie along a crossover
// shortcut wins over the real revenue sweep (the 1 shortcut into South
// Ferry over a reversing crossover). The penalty loses to any genuine
// need (a gap costs thousands) and wins over chord-noise emissions.
var crossoverWays map[string]bool

func SetCrossoverWays(m map[string]bool) { crossoverWays = m }

// wayLevels: vertical class per way (+1 elevated, -1 tunnel, 0 surface).
// A walk step directly between opposite classes is a physical
// impossibility — a train reaches an el from a tunnel through ramps, never
// by teleporting through the street. Stacked alignments (the 60th St tube
// under the Queensboro Plaza el) weld together in 2D and invite exactly
// that arbitrage.
var wayLevels map[string]int

func SetWayLevels(m map[string]int) { wayLevels = m }

// wayRailClass: the OSM railway= class per way. A metro route does not
// ride light-rail steel that happens to hug its shape (the O'Hare
// people-mover parallels the Blue Line exactly where the GTFS shape
// drifts off the subway). The penalty only applies when compatible-class
// track is actually present at the sample — systems that genuinely run on
// another class (SIR on railway=rail) see uniform costs and are unmoved.
var wayRailClass map[string]string

func SetWayRailClass(m map[string]string) { wayRailClass = m }

func classCompat(routeType int, cls string) bool {
	if cls == "" {
		return true
	}
	switch mode.Of(routeType) {
	case mode.Metro:
		return cls == "subway"
	case mode.Tram, mode.Cable: // SF cable cars ride tram-class street track
		// "aerial" and "monorail" are admissible because feeds mislabel
		// them as trams (Roosevelt Island Tram and the JFK AirTrain are
		// both route_type 0): with their real steel barred, the no-compat
		// leniency put the tramway on the N·R·W's 60th St tunnel and the
		// AirTrain on the LIRR mainline — contaminated route sets, moved
		// SPLIT boundaries, four drawn breaks.
		return cls == "light_rail" || cls == "tram" ||
			cls == "aerial" || cls == "monorail"
	case mode.Regional:
		// light_rail is admissible for rail-typed routes: light metros get
		// GTFS-typed 2 in the wild (the DLR), and its viaducts share
		// corridors with real rail — with light_rail excluded, the class
		// penalty pushed the DLR onto the c2c mainline beside it and the
		// drawn line jumped back at every station
		return cls == "rail" || cls == "narrow_gauge" || cls == "light_rail"
	case mode.Monorail:
		return cls == "monorail"
	case mode.Funicular:
		return cls == "funicular"
	case mode.Aerial:
		return cls == "aerial"
	case mode.Bus:
		return cls == "street"
	case mode.Ferry:
		return cls == "seaway"
	}
	return true
}

// compat is classCompat widened by what the route's own shapes showed.
func (m *matcher) compat(pat gtfs.Pattern, cls string) bool {
	return classCompat(pat.Route.Type, cls) || m.admit[pat.Route.ID][cls]
}

// admitAlone: how far a route's shape must run on another class of track,
// with none of its own class in reach, before that class is its own too.
const admitAlone = 1000.0

// admittedClasses reads, from each route's shapes, which track classes it
// rides beyond the ones its GTFS type implies. The type says what a
// service is called, not what it runs on, and the two part company all
// over Europe: FGC's suburban trains are typed rail and leave Barcelona
// in a tunnel mapped as subway; the Bakerloo is a metro and runs on
// Network Rail's tracks from Queen's Park to Harrow. classCompat alone
// leaves such a route unpenalised only while NO native track is in reach
// — and the moment some appears beside it (Renfe's main line at Gornal,
// the Metropolitan at Kenton) the route is pushed onto that instead:
// 41% of FGC's pattern-km rode off their own shape and four patterns
// failed outright.
//
// A class is admitted for a route when one of its shapes lies on that
// class — within admitNear of it — for admitAlone metres with no native
// track in reach at all. That is the route showing where it runs, not a
// shape drifting: the O'Hare people-mover hugs the Blue Line's shape only
// where the Blue Line's own subway is right there, so it earns nothing.
// Chords are skipped (they are not observations), and the long-chord
// rule in emitSample keeps to the native classes regardless — a shape
// with a hole in it has shown nothing about where the hole runs.
//
// A route with no native track under ANY of its shapes is not straying
// onto another class, it is simply mistyped — Santiago's Metrotren is
// published as a tram and runs its whole length on the national main
// line. For such a route the admitted class is native in every sense,
// long chords included (retyped): its shape has a vertex every one to
// three kilometres, so held to the long-chord rule it had no candidates
// for most of its length and was bridged for 26 km over the track it
// runs on.
func patternLayerID(routeType int) uint8 {
	switch mode.Of(routeType) {
	case mode.Bus:
		return 1
	case mode.Ferry:
		return 2
	}
	return 0
}

func (m *matcher) admittedClasses(patterns []gtfs.Pattern, frame geo.Frame) (admit, retyped map[string]map[string]bool) {
	if wayRailClass == nil {
		return nil, nil
	}
	const admitNear, step, chord = 15.0, 30.0, 600.0
	type patAdmit struct {
		routeID   string
		nativeRun float64
		alone     map[string]float64
	}
	perPat := make([]patAdmit, len(patterns))
	pieceLayer := m.g.pieceLayer
	pieceClass := m.g.pieceClass
	geo.ParForAll(0, len(patterns), func(pi int) {
		pat := patterns[pi]
		if len(pat.Shape) < 2 {
			return
		}
		wantLayer := patternLayerID(pat.Route.Type)
		alone := map[string]float64{}
		var nativeRun float64
		prev := frame.ToXY(pat.Shape[0])
		layerFilter := func(piece int) bool {
			return pieceLayer[piece] == wantLayer
		}
		for _, ll := range pat.Shape[1:] {
			cur := frame.ToXY(ll)
			d := prev.Dist(cur)
			if d <= 0 || d > chord {
				prev = cur
				continue
			}
			n := int(math.Ceil(d / step))
			segStep := d / float64(n)
			for k := 0; k < n; k++ {
				t := (float64(k) + 0.5) / float64(n)
				q := geo.Pt{X: prev.X + (cur.X-prev.X)*t, Y: prev.Y + (cur.Y-prev.Y)*t}
				native := false
				best, bestD := "", admitNear
				m.g.grid.NearProject(q, m.p.Reach, layerFilter, func(piece int, _, pd float64) {
					if native {
						return
					}
					cls := pieceClass[piece]
					if classCompat(pat.Route.Type, cls) {
						native = true
						return
					}
					if pd <= bestD {
						best, bestD = cls, pd
					}
				})
				if native {
					nativeRun += segStep
				} else if best != "" {
					alone[best] += segStep
				}
			}
			prev = cur
		}
		perPat[pi] = patAdmit{routeID: pat.Route.ID, nativeRun: nativeRun, alone: alone}
	})
	out := map[string]map[string]bool{}
	nativeRun := map[string]float64{}
	for _, r := range perPat {
		if r.routeID == "" {
			continue
		}
		nativeRun[r.routeID] += r.nativeRun
		for cls, run := range r.alone {
			if run < admitAlone {
				continue
			}
			if out[r.routeID] == nil {
				out[r.routeID] = map[string]bool{}
				if dbgMatch {
					println("ADMIT", r.routeID, cls, int(run), "m")
				}
			}
			out[r.routeID][cls] = true
		}
	}
	retyped = map[string]map[string]bool{}
	for id, cls := range out {
		if nativeRun[id] == 0 {
			retyped[id] = cls
		}
	}
	return out, retyped
}

// bridgeOvershoot is how far a piece may run past the point where the
// shape leaves it (or before the point where the shape rejoins it) before
// a gap bridge takes over mid-piece instead of at the piece's node.
const bridgeOvershoot = 40.0

// walkDetour: how much further than the straight line between its
// anchors a gap-filling walk may run before the other track of the pair
// is tried — and by how much that must shorten it to be taken.
const walkDetour = 300.0

// sameEdgeSlack: how much more shape than piece may lie between leaving
// a directed edge and rejoining it further along for the two to count as
// one ride (a real loop back onto the edge takes far more).
const sameEdgeSlack = 300.0

// termWalkMin: the shortest opening or closing gap worth walking from
// the terminus instead of bridging.
const termWalkMin = 200.0

// chordCollapse: a shape segment longer than this is a chord — no
// observation of where the route runs between its ends.
const chordCollapse = 1000.0

// termOverrun: how far a terminal piece may run past the end of the shape
// before it is cut there (the terminal-cut pass handles anything less).
const termOverrun = 600.0

// tramBridgeMax: the longest stretch of trackless shape a tram route is
// bridged across; past it the stretch is a bus and is not drawn.
const tramBridgeMax = 400.0

// skeletonSpacing: mean vertex spacing at which a shape is a list of
// stations rather than a traced line.
const skeletonSpacing = 500.0

// islandMax: the longest run of track, by shape arc, that can count as an
// island between two longer gaps and be bridged through.
const islandMax = 200.0

// mateReach: how far apart the two tracks of one line may be at an anchor
// (the same range SPLIT calls mates).
const mateReach = 12.0

// mates lists the directed edges running beside one end of edge e — its
// To end when atEnd, else its From end — within mateReach, the same way,
// on the same layer: the other track of the pair. Nearest first.
func (m *matcher) mates(e int, atEnd bool) []int {
	g := m.g
	line := g.edges[e].Line
	at, arc := g.nodes[g.edges[e].From].At, 0.0
	if atEnd {
		at, arc = g.nodes[g.edges[e].To].At, line.Len()
	}
	tan := line.TangentAtArc(arc, 10)
	layer := ""
	if wayRailClass != nil {
		layer = wayLayer(wayRailClass[g.edges[e].Way])
	}
	type cand struct {
		edge int
		d    float64
	}
	var cs []cand
	g.grid.Near(at, mateReach, func(piece int) {
		if piece == g.edges[e].Piece {
			return
		}
		if wayRailClass != nil && wayLayer(wayRailClass[g.edges[2*piece].Way]) != layer {
			return
		}
		pa, d := g.pieces[piece].ProjectArc(at)
		if d > mateReach {
			return
		}
		dot := g.pieces[piece].TangentAtArc(pa, 10).Dot(tan)
		if math.Abs(dot) < 0.9 {
			return
		}
		dir := 0
		if dot < 0 {
			dir = 1
		}
		cs = append(cs, cand{2*piece + dir, d})
	})
	sort.Slice(cs, func(a, b int) bool {
		if cs[a].d != cs[b].d {
			return cs[a].d < cs[b].d
		}
		return cs[a].edge < cs[b].edge
	})
	out := make([]int, len(cs))
	for i, c := range cs {
		out[i] = c.edge
	}
	return out
}

// patternLayer: which physical layer a pattern's candidates come from.
// The hard bucket in emitSample — layers never mix, so a train can never
// ride a ferry lane across a river where its own bridge is unmapped (the
// no-compat leniency would shrug), and ferry lanes never eat rail
// candidate slots.
func patternLayer(routeType int) string {
	switch mode.Of(routeType) {
	case mode.Bus:
		return "street"
	case mode.Ferry:
		return "seaway"
	}
	return "rail"
}

func wayLayer(cls string) string {
	if cls == "street" || cls == "seaway" {
		return cls
	}
	return "rail"
}

const classPen = 100.0

const crossoverPen = 120.0
const levelJumpPen = 300.0

// servicePen: riding TAGGED yard steel as a walk intermediate. Above
// crossoverPen (a crossover is normal switching; a yard walk is an
// exceptional movement) and far below a gap, so genuine through-running
// on yard track (Suburbano's terminal throat) still beats GAP while no
// mainline detour under ~700 m per yard piece ever loses to a yard
// shortcut.
const servicePen = 220.0

// Match path-matches each GTFS pattern onto the mode-appropriate OSM layer
// (rails for trains, roads for buses, sea routes for ferries). Owner's
// rules: routes on similar paths MUST land on the same matched path; no
// jumping between paths — always follow real ways, with crossover segments
// (short ways connecting longer ways: switches, median turns) penalized;
// mainlines only — spurs and yards ignored except at station terminals.
func Match(patterns []gtfs.Pattern, ways []bundle.Track, frame geo.Frame) ([]Path, error) {
	g := buildTrackGraphCached(ways)
	p := defaultMatchParams()

	m := &matcher{g: g, p: p,
		usedBy:       map[int]map[string]bool{},
		usedColor:    map[int]map[string]bool{},
		walks:        map[[2]int]walkRes{},
		fwdWalks:     map[[2]int]walkRes{},
		reach:        make([][]reachEdge, len(g.edges)),
		reachBuilt:   make([]bool, len(g.edges)),
		candSlot:     make([]int, len(g.edges)),
		candStamp:    make([]uint32, len(g.edges)),
		bonusVal:     make([]float64, len(g.pieces)),
		bonusStamp:   make([]uint32, len(g.pieces)),
	}

	// Every shape is measured against the network before anything matches:
	// a distrusted shape (see Distrust) may not serve as gap-bridging
	// truth, because bridging a lying shape draws its lie — the Gold
	// Runner's road-traced shape turned Stockton–Modesto into 15 km
	// straight chords while three honest siblings rode the BNSF beside it.
	off := make([]float64, len(patterns))
	holed := make([]bool, len(patterns))
	geo.ParForAll(0, len(patterns), func(i int) {
		off[i] = m.offNetworkFrac(patterns[i], frame)
		holed[i] = m.holedShape(patterns[i], frame)
	})
	detour := detourShapes(patterns, frame)
	trusted := func(i int) bool { return off[i] <= p.Distrust && !detour[i] && !holed[i] }
	m.admit, m.retyped = m.admittedClasses(patterns, frame)

	// canonical patterns first: heaviest service defines the shared paths
	// that later patterns converge onto (owner's rule 1.1). Distrusted
	// patterns go LAST regardless of service weight, so every liar finds
	// its route's honest steel already laid down to borrow.
	order := make([]int, len(patterns))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		if ta, tb := trusted(order[a]), trusted(order[b]); ta != tb {
			return ta
		}
		pa, pb := patterns[order[a]], patterns[order[b]]
		if pa.Trips != pb.Trips {
			return pa.Trips > pb.Trips
		}
		if pa.Route.ID != pb.Route.ID {
			return pa.Route.ID < pb.Route.ID
		}
		return pa.ShapeID < pb.ShapeID
	})

	m.piers = ferryPiers(patterns, frame)

	// Pipelined bounded-memory precomputation: workers prepare upcoming
	// trusted non-ferry patterns in `order` while the main goroutine runs
	// Viterbi + assemble on the current pattern. Keeping only a small window
	// (2*nw patterns) live keeps candidate buffers hot in L3 cache and
	// recycles backing arrays to avoid page-fault / madvise storms.
	nw := runtime.GOMAXPROCS(0)
	if nw < 1 {
		nw = 1
	}
	winSize := nw * 2
	if winSize > len(order) {
		winSize = len(order)
	}
	candPool := make(chan []candidate, winSize+2)
	type prepSlot struct {
		done chan struct{}
		pre  *preparedPat
	}
	slots := make([]prepSlot, len(order))
	for pos := range order {
		slots[pos].done = make(chan struct{})
	}
	workCh := make(chan int, winSize)
	var prepWG sync.WaitGroup
	for w := 0; w < nw; w++ {
		prepWG.Add(1)
		go func() {
			defer prepWG.Done()
			sc := emitScratch{near: make([]emitPC, 0, 64), part: make([]emitPC, 0, 64)}
			for pos := range workCh {
				oi := order[pos]
				if trusted(oi) && mode.Of(patterns[oi].Route.Type) != mode.Ferry {
					var buf []candidate
					select {
					case buf = <-candPool:
						buf = buf[:0]
					default:
					}
					slots[pos].pre = m.preparePat(patterns[oi], frame, nil, buf, &sc)
				}
				close(slots[pos].done)
			}
		}()
	}
	enq := 0
	enqueueMore := func() {
		for enq < len(order) && enq-0 < winSize {
			workCh <- enq
			enq++
		}
	}
	enqueueMore()

	var out []Path
	var laid []Path // trusted patterns' paths — the guide pool
	for pos, oi := range order {
		// Keep the worker pipeline fed up to winSize ahead of pos.
		for enq < len(order) && enq-pos < winSize {
			workCh <- enq
			enq++
		}
		<-slots[pos].done
		pre := slots[pos].pre
		slots[pos].pre = nil

		pat := patterns[oi]
		var guide []geo.Pt
		var guideID string
		if !trusted(oi) {
			guide, guideID = guideFor(pat, laid, frame)
			if dbgMatch {
				println("DISTRUST", pat.Route.ID, pat.ShapeID,
					"off-network", int(off[oi]*100), "% guide", guideID)
			}
		}
		path, ok := Path{}, false
		if mode.Of(pat.Route.Type) == mode.Ferry {
			path, ok = m.routeFerry(pat, frame)
		}
		if !ok {
			path, ok = m.matchOnePrepared(pat, frame, guide, pre)
		}
		if pre != nil && cap(pre.candBuf) > 0 {
			select {
			case candPool <- pre.candBuf[:0]:
			default:
			}
		}
		if !ok {
			continue
		}
		path.Guide = guideID
		if trusted(oi) {
			laid = append(laid, path)
		}
		out = append(out, path)
	}
	close(workCh)
	prepWG.Wait()
	return out, nil
}

// detourRatio: how much longer than its twin a shape may be before it
// stops being that route's geometry. Two patterns of one route making the
// same calls between the same terminals ride the same line; a one-way
// loop or a flyover costs a few percent, never half again.
const detourRatio = 1.5

// detourShapes flags shapes that are on the network but not on their own
// line: a sibling of the same route makes the same calls, in either
// direction, with a shape that passes every one of them, and this shape
// is more than detourRatio times its length. offNetworkFrac cannot see
// these — every vertex sits on real steel, just someone else's. TfL's
// Waterloo→Bank shape runs the Northern line down to Kennington and back
// up through London Bridge, 5.8 km for a 2.3 km shuttle, and drew a
// Waterloo & City ribbon beside the Northern line the whole way; its
// Bank→Waterloo twin is faithful.
//
// Calls are compared by position, not id: feeds number each platform, so
// the two directions of one line share no stop ids at all. And the
// shorter twin must reach its own stops before it may accuse the longer
// one — the Circle's Hammersmith→Edgware Road shape arrives here with its
// loop excised, 6 km for 37 calls, and it is the 27 km twin that is
// telling the truth. Flagged shapes are distrusted exactly like
// off-network ones: matched last, guided by the sibling's laid path,
// never used as gap-bridging truth.
func detourShapes(patterns []gtfs.Pattern, frame geo.Frame) []bool {
	const stopTol = 300.0 // as guideFor: platforms of one station
	type sib struct {
		i      int
		stops  []geo.Pt
		length float64
		honest bool // the shape passes every call
	}
	byRoute := map[string][]sib{}
	for i, pat := range patterns {
		if len(pat.Shape) < 2 || len(pat.StopLL) < 2 {
			continue
		}
		pts := make([]geo.Pt, len(pat.Shape))
		for j, ll := range pat.Shape {
			pts[j] = frame.ToXY(ll)
		}
		line := geo.NewLine(pts)
		x := sib{i: i, length: line.Len(), honest: true}
		located := true
		for _, ll := range pat.StopLL {
			if ll == (geo.LL{}) {
				located = false
				break
			}
			q := frame.ToXY(ll)
			x.stops = append(x.stops, q)
			if _, d := line.ProjectArc(q); d > stopTol {
				x.honest = false
			}
		}
		if located {
			byRoute[pat.Route.ID] = append(byRoute[pat.Route.ID], x)
		}
	}
	sameCalls := func(a, b []geo.Pt) bool {
		if len(a) != len(b) {
			return false
		}
		fwd, rev := true, true
		for k := range a {
			fwd = fwd && a[k].Sub(b[k]).Norm() < stopTol
			rev = rev && a[k].Sub(b[len(b)-1-k]).Norm() < stopTol
		}
		return fwd || rev
	}
	out := make([]bool, len(patterns))
	for _, sibs := range byRoute {
		for _, x := range sibs {
			for _, y := range sibs {
				if y.honest && x.length > detourRatio*y.length && sameCalls(x.stops, y.stops) {
					out[x.i] = true
					break
				}
			}
		}
	}
	return out
}

// holeChord is the shortest straight shape segment that can be a hole: a
// stretch the shape writer had nothing for and closed with a ruler.
const holeChord = 1500.0

// holedShape reports a shape with a hole in it: one straight segment over
// holeChord long that mostly runs where there is no track of its layer.
// Every vertex of such a shape sits on steel, so offNetworkFrac passes it,
// and then the hole is bridged as drawn — TfL's fast Metropolitan shape
// jumps 7 km from Wembley Park to Finchley Road and drew a spur off the
// line at each end of the jump. A long straight segment that DOES follow
// track (a tunnel, a causeway) is a decimated shape, not a hole, and stays
// trusted. Flagged shapes are distrusted like the others: matched last and
// guided by an honest sibling's laid path where one exists.
func (m *matcher) holedShape(pat gtfs.Pattern, frame geo.Frame) bool {
	wantLayer := patternLayer(pat.Route.Type)
	for i := 1; i < len(pat.Shape); i++ {
		a, b := frame.ToXY(pat.Shape[i-1]), frame.ToXY(pat.Shape[i])
		d := a.Dist(b)
		if d < holeChord {
			continue
		}
		n := int(d / 100)
		bare := 0
		for k := 1; k < n; k++ {
			q := geo.Lerp(a, b, float64(k)/float64(n))
			near := false
			m.g.grid.Near(q, m.p.Reach, func(piece int) {
				if near {
					return
				}
				if wayRailClass != nil &&
					wayLayer(wayRailClass[m.g.edges[2*piece].Way]) != wantLayer {
					return
				}
				near = true
			})
			if !near {
				bare++
			}
		}
		if 2*bare > n-1 {
			return true
		}
	}
	return false
}

// offNetworkFrac: the arc-weighted fraction of a pattern's shape VERTICES
// with no same-layer track within Reach. Vertices, not resampled chords —
// a decimated shape's vertices sit on the steel it means (the Gold
// Runner's 5 km-chord shapes land within 40 m of the BNSF at every
// vertex, and the chord/confidence machinery handles the spans between),
// while a road-traced shape parks vertex after vertex on asphalt. Class
// is NOT checked, only layer: a regional shape hugging subway steel in a
// shared corridor is still an honest statement of where the train runs.
func (m *matcher) offNetworkFrac(pat gtfs.Pattern, frame geo.Frame) float64 {
	if len(pat.Shape) < 2 {
		return 0
	}
	wantLayer := patternLayer(pat.Route.Type)
	pts := make([]geo.Pt, len(pat.Shape))
	for i, ll := range pat.Shape {
		pts[i] = frame.ToXY(ll)
	}
	var offArc, total float64
	for i, q := range pts {
		w := 0.0
		if i > 0 {
			w += q.Dist(pts[i-1]) / 2
		}
		if i < len(pts)-1 {
			w += q.Dist(pts[i+1]) / 2
		}
		if w == 0 {
			continue
		}
		near := false
		m.g.grid.Near(q, m.p.Reach, func(piece int) {
			if near {
				return
			}
			if wayRailClass != nil &&
				wayLayer(wayRailClass[m.g.edges[2*piece].Way]) != wantLayer {
				return
			}
			near = true
		})
		total += w
		if !near {
			offArc += w
		}
	}
	if total == 0 {
		return 0
	}
	return offArc / total
}

// guideFor finds, for a pattern whose own shape is distrusted, the matched
// path of an honest sibling to ride instead: same route, and both of the
// pattern's terminals on the sibling's steel (the reverse twin is the
// usual donor — the Gold Runner's Sacramento-bound shape is road junk, its
// Bakersfield-bound twin is faithful). Terminals are the only stop
// positions a Pattern carries, so a same-terminal different-via sibling
// could in principle mislead — but the pattern's own shape is unusable
// garbage, and the sibling's steel is the best statement of the route
// anyone has. No donor found means no guide: the pattern matches on its
// own shape exactly as before, because a lying shape with no honest
// sibling is still the only geometry that exists (LESSONS #8 feeds with
// whole branches missing from OSM must keep bridging).
func guideFor(pat gtfs.Pattern, laid []Path, frame geo.Frame) ([]geo.Pt, string) {
	if pts, id := guideBetween(pat, laid, frame.ToXY(pat.TermA), frame.ToXY(pat.TermB)); id != "" ||
		pat.TermAID == "" || pat.TermBID == "" || len(pat.Shape) < 2 {
		if pat.TermAID == "" || pat.TermBID == "" {
			return nil, ""
		}
		return pts, id
	}
	// A pattern clipped to the build window keeps its real terminals, which
	// now lie outside the window where no sibling's path reaches. Its shape
	// ends ARE in the window, and a sibling passing both is the same donor.
	return guideBetween(pat, laid, frame.ToXY(pat.Shape[0]), frame.ToXY(pat.Shape[len(pat.Shape)-1]))
}

func guideBetween(pat gtfs.Pattern, laid []Path, a, b geo.Pt) ([]geo.Pt, string) {
	// a terminal sits beside the steel, not on it (platforms, station
	// throats); a wrong-branch sibling misses by kilometres
	const termTol = 300.0
	best := -1
	bestMiss := math.Inf(1)
	for i, p := range laid {
		if p.Pattern.Route.ID != pat.Route.ID {
			continue
		}
		_, da := p.Line.ProjectArc(a)
		_, db := p.Line.ProjectArc(b)
		if da > termTol || db > termTol {
			continue
		}
		if da+db < bestMiss {
			best, bestMiss = i, da+db
		}
	}
	if best < 0 {
		return nil, ""
	}
	donor := laid[best]
	pts := donor.Line.Pts
	arcA, _ := donor.Line.ProjectArc(a)
	arcB, _ := donor.Line.ProjectArc(b)
	if arcA > arcB { // donor runs the other way — ride it in reverse
		rev := make([]geo.Pt, len(pts))
		for i, q := range pts {
			rev[len(pts)-1-i] = q
		}
		pts = rev
	}
	return pts, donor.Pattern.ShapeID
}

type reachEdge struct {
	to           int
	costTurn     float64 // cost when turns[i] == true (reversals allowed)
	viaLenTurn   float64
	costNoTurn   float64 // cost when turns[i] == false (reversal-free or +unshapedReversePen)
	viaLenNoTurn float64
}

type matcher struct {
	g         *trackGraph
	p         matchParams
	usedBy    map[int]map[string]bool // piece → route ids that ride it
	usedColor map[int]map[string]bool // piece → colors that ride it
	walks     map[[2]int]walkRes
	fwdWalks  map[[2]int]walkRes // reversal-free walks, where they differ
	ws        walkScratch        // walk() is serial (Viterbi + assemble): safe to reuse
	// per-source single-source bounded Dijkstra cache: replaces O(|prevs|*|cands|)
	// map[[2]int]walkRes lookups and unreachable-pair Dijkstras in Viterbi.
	reach      [][]reachEdge
	reachBuilt []bool
	// arrival scratch for walkAllFrom
	arrStamp   []uint32
	arrEpoch   uint32
	arrCost    []float64
	arrViaLen  []float64
	arrRev     []bool
	arrTouched []int
	// forward-push Viterbi scratch (reused across samples & patterns)
	candSlot   []int
	candStamp  []uint32
	candEpoch  uint32
	bonusVal   []float64
	bonusStamp []uint32
	bonusEpoch uint32
	dpPrevFlat []int32
	dpPrevRows [][]int32
	prevCost   []float64
	curCost    []float64
	bestCost   []float64
	bestPrev   []int
	// admit: route id → track classes the route rides beyond those its
	// GTFS type implies (see admittedClasses)
	admit map[string]map[string]bool
	// retyped: the subset of admit whose route has no native track at
	// all — the feed mistyped it, and the admitted class is its own
	retyped map[string]map[string]bool
	piers   []geo.Pt // every ferry stop of the feed (ferryPiers)
}

// walkScratch replaces walk()'s per-call map and slice allocations with
// epoch-stamped arrays — same membership answers, same values, no churn.
type walkScratch struct {
	cost, wlen []float64
	stamp      []uint32
	epoch      uint32
	arena      []wlabel
	pq         walkPQ
}

type wlabel struct {
	edge     int
	prevIdx  int
	cost     float64
	walkLen  float64
	reverses bool
}

type walkRes struct {
	cost     float64
	via      []int // intermediate directed edges, exclusive of both ends
	ok       bool
	viaLen   float64 // total length of via
	reverses bool    // crosses a switch tip onto or off yard steel
}

type candidate struct {
	edge int     // directed edge id
	emit float64 // emission cost at this sample
	arc  float64 // where the sample projects along the edge, in riding direction
}

type emitPC struct {
	piece int
	d     float64
	arc   float64
}

type emitScratch struct {
	near []emitPC
	part []emitPC
}

// emitSample computes one sample's candidate list and gap emission.
func (m *matcher) emitSample(pat gtfs.Pattern, q geo.Pt, i int, shape *geo.Line,
	shapeArc func(int) float64, sampleConf func(float64) (float64, float64, float64),
	cands [][]candidate, candBuf *[]candidate, gapEmit []float64, sc *emitScratch) {

	tan := shape.TangentAtArc(shapeArc(i), 15)
	w, spread, seg := sampleConf(shapeArc(i))
	const chordBar = 1000.0
	const chordAlign = 0.8 // cos 37°
	longChord := seg > chordBar
	reach, maxCand := m.p.Reach, m.p.MaxCand
	if spread > 0 {
		reach += spread
		maxCand += 8
	}
	wantLayer := patternLayerID(pat.Route.Type)
	near := sc.near[:0]
	var layerFilter func(int) bool
	if wayRailClass != nil {
		pieceLayer := m.g.pieceLayer
		layerFilter = func(piece int) bool {
			return pieceLayer[piece] == wantLayer
		}
	}
	m.g.grid.NearProject(q, reach, layerFilter, func(piece int, arc, d float64) {
		near = append(near, emitPC{piece, d, arc})
	})
	sc.near = near
	// Insertion sort for small near slices; sort.Slice for larger.
	if len(near) <= 32 {
		for a := 1; a < len(near); a++ {
			v := near[a]
			b := a - 1
			for b >= 0 && near[b].d > v.d {
				near[b+1] = near[b]
				b--
			}
			near[b+1] = v
		}
	} else {
		sort.Slice(near, func(a, b int) bool { return near[a].d < near[b].d })
	}
	if len(near) > maxCand {
		part := sc.part[:0]
		for _, c := range near {
			if !m.g.isYard[2*c.piece] {
				part = append(part, c)
			}
		}
		for _, c := range near {
			if m.g.isYard[2*c.piece] {
				part = append(part, c)
			}
		}
		sc.part = part
		near = part[:maxCand]
	}
	pieceClass := m.g.pieceClass
	hasCompat := false
	if wayRailClass != nil {
		for _, c := range near {
			if m.compat(pat, pieceClass[c.piece]) {
				hasCompat = true
				break
			}
		}
	}
	usable := false
	start := len(*candBuf)
	for _, c := range near {
		cls := pieceClass[c.piece]
		if longChord && wayRailClass != nil &&
			!classCompat(pat.Route.Type, cls) &&
			!m.retyped[pat.Route.ID][cls] {
			continue
		}
		compat := !hasCompat || m.compat(pat, cls)
		if !hasCompat && wayRailClass != nil && c.d > m.p.GapFree &&
			!m.compat(pat, cls) {
			continue
		}
		ptan := m.g.pieces[c.piece].TangentAtArc(c.arc, 10)
		dot := ptan.Dot(tan)
		if longChord && math.Abs(dot) < chordAlign {
			continue
		}
		if compat && c.d < m.p.GapFree && math.Abs(dot) >= 0.5 {
			usable = true
		}
		pen := 0.0
		if !compat {
			pen = classPen
		}
		if m.g.isYard[2*c.piece] {
			pen += m.p.YardEmit
		}
		pLen := m.g.pieces[c.piece].Len()
		*candBuf = append(*candBuf,
			candidate{2 * c.piece, w*(c.d+m.p.WHead*(1-dot)) + pen, c.arc},
			candidate{2*c.piece + 1, w*(c.d+m.p.WHead*(1+dot)) + pen, pLen - c.arc},
		)
	}
	if len(*candBuf) > start {
		cands[i] = (*candBuf)[start:len(*candBuf):len(*candBuf)]
	}
	gapEmit[i] = barredGap
	if !usable {
		gapEmit[i] = m.p.GapCost
	}
}

type preparedPat struct {
	shape   *geo.Line
	n       int
	cands   [][]candidate
	candBuf []candidate
	gapEmit []float64
	reach   []float64
	turns   []bool
}

// preparePat computes all purely geometric, order-independent per-sample tables
// for one pattern (candidates without convergence bonus, gapEmit, reach, turns).
func (m *matcher) preparePat(pat gtfs.Pattern, frame geo.Frame, guide []geo.Pt, candBuf []candidate, sc *emitScratch) *preparedPat {
	pts := guide
	if len(pts) < 2 {
		pts = make([]geo.Pt, len(pat.Shape))
		for i, ll := range pat.Shape {
			pts[i] = frame.ToXY(ll)
		}
	}
	shape := geo.NewLine(pts)
	if shape.Len() < 2*m.p.SampleDs {
		return nil
	}
	ds := m.p.SampleDs
	if m.p.MaxSamples > 0 {
		if need := shape.Len() / float64(m.p.MaxSamples); need > ds {
			ds = need
		}
	}
	samples := shape.Resample(ds)
	n := len(samples)
	shapeArc := func(i int) float64 { return shape.Len() * float64(i) / float64(n-1) }

	vertArc := make([]float64, len(pts))
	for i := 1; i < len(pts); i++ {
		vertArc[i] = vertArc[i-1] + pts[i].Dist(pts[i-1])
	}
	const denseSpacing = 60.0
	sampleConf := func(arc float64) (weight, spread, seg float64) {
		lo, hi := 0, len(vertArc)-1
		for lo+1 < hi {
			mid := (lo + hi) / 2
			if vertArc[mid] <= arc {
				lo = mid
			} else {
				hi = mid
			}
		}
		seg = vertArc[hi] - vertArc[lo]
		if seg <= denseSpacing {
			return 1, 0, seg
		}
		return math.Max(0.05, denseSpacing/seg), math.Min(400, seg/2), seg
	}

	cands := make([][]candidate, n)
	wantCap := n * min(m.p.MaxCand*2, 28)
	if cap(candBuf) < wantCap {
		candBuf = make([]candidate, 0, wantCap)
	} else {
		candBuf = candBuf[:0]
	}
	gapEmit := make([]float64, n)
	if sc == nil {
		sc = &emitScratch{near: make([]emitPC, 0, 64), part: make([]emitPC, 0, 64)}
	}
	for i := 0; i < n; i++ {
		m.emitSample(pat, samples[i], i, shape, shapeArc, sampleConf, cands, &candBuf, gapEmit, sc)
	}

	reach := make([]float64, n)
	for i := 1; i < n; i++ {
		reach[i] = m.p.MaxWalk + shape.Len()/float64(n-1)
		for _, j := range [2]int{i - 1, i} {
			if _, spread, seg := sampleConf(shapeArc(j)); spread > 0 {
				reach[i] += seg
			}
		}
	}
	const turnWin = 3
	tans := make([]geo.Pt, n)
	for i := range tans {
		tans[i] = shape.TangentAtArc(shapeArc(i), 15)
	}
	turns := make([]bool, n)
	for i := 1; i < n; i++ {
	scan:
		for a := intMax(0, i-1-turnWin); a < i; a++ {
			for b := i; b <= intMin(n-1, i+turnWin); b++ {
				if tans[a].Dot(tans[b]) < -0.5 {
					turns[i] = true
					break scan
				}
			}
		}
	}
	return &preparedPat{shape: shape, n: n, cands: cands, candBuf: candBuf, gapEmit: gapEmit, reach: reach, turns: turns}
}

// matchOne matches one pattern. A non-empty guide replaces the pattern's
// own shape as the DP's observation sequence (guideFor: an honest
// sibling's already-matched path); the pattern's stops, service and
// terminals are untouched — only the geometry the match chases changes.
func (m *matcher) matchOne(pat gtfs.Pattern, frame geo.Frame, guide []geo.Pt) (Path, bool) {
	return m.matchOnePrepared(pat, frame, guide, nil)
}

func (m *matcher) matchOnePrepared(pat gtfs.Pattern, frame geo.Frame, guide []geo.Pt, pre *preparedPat) (Path, bool) {
	if pre == nil {
		pre = m.preparePat(pat, frame, guide, nil, nil)
		if pre == nil {
			return Path{}, false
		}
	}
	shape := pre.shape
	n := pre.n
	cands := pre.cands
	gapEmit := pre.gapEmit
	reach := pre.reach
	turns := pre.turns
	shapeArc := func(i int) float64 { return shape.Len() * float64(i) / float64(n-1) }

	// Apply convergence bonus from already-matched patterns.
	// Cache bonus per distinct piece for this pattern (typically ~150 pieces
	// instead of ~40,000 candidate entries) to avoid repeated nested map lookups.
	wantLayer := patternLayer(pat.Route.Type)
	if wantLayer != "street" && len(m.usedBy) > 0 {
		rid, col := pat.Route.ID, pat.Route.Color
		m.bonusEpoch++
		if m.bonusEpoch == 0 {
			clear(m.bonusStamp)
			m.bonusEpoch = 1
		}
		bEpoch := m.bonusEpoch
		bStamp := m.bonusStamp
		bVal := m.bonusVal
		for i := 0; i < n; i++ {
			row := cands[i]
			for j := range row {
				piece := row[j].edge >> 1
				var bonus float64
				if bStamp[piece] == bEpoch {
					bonus = bVal[piece]
				} else {
					bStamp[piece] = bEpoch
					if ub := m.usedBy[piece]; len(ub) > 0 {
						if ub[rid] {
							bonus = m.p.BonusRoute
						} else if m.usedColor[piece][col] {
							bonus = m.p.BonusColor
						} else {
							bonus = m.p.BonusOther
						}
					}
					bVal[piece] = bonus
				}
				row[j].emit -= bonus
			}
		}
	}

	// PORTOLAN_DBGM2=<route>:<shape> dumps the emission table for ONE
	// pattern — the way to see WHY a stretch went to GAP instead of
	// theorizing about it. Debug family (PORTOLAN_DBG*).
	if want := dbgMatch2; want != "" &&
		want == pat.Route.ID+":"+pat.ShapeID {
		for i := 0; i < n; i++ {
			best := math.Inf(1)
			for _, c := range cands[i] {
				if c.emit < best {
					best = c.emit
				}
			}
			println("EMIT", i, "cands", len(cands[i]),
				"best", int(best), "gap", int(gapEmit[i]))
		}
	}

	// Viterbi with compact 4-byte-per-slot backtrack table (dpPrevFlat) and
	// L1-resident ping-pong cost rows (prevCost/curCost) + forward-push over
	// per-source bounded Dijkstra reachability lists (zero map lookups).
	totalSlots := 0
	maxRow := 0
	for i := 0; i < n; i++ {
		sz := len(cands[i]) + 1
		totalSlots += sz
		if sz > maxRow {
			maxRow = sz
		}
	}
	if cap(m.dpPrevFlat) < totalSlots {
		m.dpPrevFlat = make([]int32, totalSlots)
	} else {
		m.dpPrevFlat = m.dpPrevFlat[:totalSlots]
	}
	if cap(m.dpPrevRows) < n {
		m.dpPrevRows = make([][]int32, n)
	} else {
		m.dpPrevRows = m.dpPrevRows[:n]
	}
	dpPrev := m.dpPrevRows
	off := 0
	for i := 0; i < n; i++ {
		sz := len(cands[i]) + 1
		dpPrev[i] = m.dpPrevFlat[off : off+sz]
		off += sz
	}
	if cap(m.prevCost) < maxRow {
		m.prevCost = make([]float64, maxRow)
		m.curCost = make([]float64, maxRow)
	}
	prevCost := m.prevCost[:len(cands[0])+1]
	curCost := m.curCost
	stateOf := func(i, slot int) int {
		if slot < len(cands[i]) {
			return cands[i][slot].edge
		}
		return gapState
	}
	prevCost[len(cands[0])] = gapEmit[0]
	dpPrev[0][len(cands[0])] = gapState
	for j, c := range cands[0] {
		prevCost[j] = c.emit
		dpPrev[0][j] = gapState
	}
	type pv struct {
		state int
		cost  float64
		arc   float64
	}
	travel := wantLayer == "street"
	stepLen := shape.Len() / float64(max(n-1, 1))
	gapSwitch := m.p.GapSwitch
	var prevs []pv
	bestCost := m.bestCost
	bestPrev := m.bestPrev
	for i := 1; i < n; i++ {
		ci := cands[i]
		nci := len(ci)
		gapSlot := nci
		prevs = prevs[:0]
		prevCands := cands[i-1]
		for j, cost := range prevCost {
			arc := 0.0
			if j < len(prevCands) {
				arc = prevCands[j].arc
			}
			prevs = append(prevs, pv{stateOf(i-1, j), cost, arc})
		}
		// Insertion sort (len(prevs) ≤ ~45): zero closure/interface overhead,
		// exact (cost asc, state asc) order.
		for a := 1; a < len(prevs); a++ {
			v := prevs[a]
			b := a - 1
			for b >= 0 && (prevs[b].cost > v.cost || (prevs[b].cost == v.cost && prevs[b].state > v.state)) {
				prevs[b+1] = prevs[b]
				b--
			}
			prevs[b+1] = v
		}

		// Stamp current sample's candidates into dense O(1) lookup table.
		m.candEpoch++
		if m.candEpoch == 0 {
			clear(m.candStamp)
			m.candEpoch = 1
		}
		cEpoch := m.candEpoch
		for j, c := range ci {
			m.candSlot[c.edge] = j
			m.candStamp[c.edge] = cEpoch
		}

		if cap(bestCost) < nci+1 {
			bestCost = make([]float64, nci+1)
			bestPrev = make([]int, nci+1)
		} else {
			bestCost = bestCost[:nci+1]
			bestPrev = bestPrev[:nci+1]
		}
		inf := math.Inf(1)
		for j := 0; j <= nci; j++ {
			bestCost[j] = inf
			bestPrev[j] = gapState
		}

		turnHere := turns[i]
		reachHere := reach[i]
		// Early-out bound: transition costs are >= 0, so once u.cost >= worstBest
		// (the largest bestCost across all slots), no remaining prev u can improve
		// any slot. Track it once all slots have been touched (or after the first
		// few prevs).
		worstBest := inf
		for ui, u := range prevs {
			if math.IsInf(u.cost, 1) || u.cost >= worstBest {
				break
			}
			if u.state == gapState {
				// gap → gap (cost 0)
				if u.cost < bestCost[gapSlot] {
					bestCost[gapSlot] = u.cost
					bestPrev[gapSlot] = gapState
				}
				// gap → candidate (cost gapSwitch)
				gc := u.cost + gapSwitch
				for j := 0; j < nci; j++ {
					if gc < bestCost[j] {
						bestCost[j] = gc
						bestPrev[j] = gapState
					}
				}
				// Every slot now has a finite upper bound <= gc; recompute worstBest.
				wb := bestCost[gapSlot]
				for j := 0; j < nci; j++ {
					if bestCost[j] > wb {
						wb = bestCost[j]
					}
				}
				worstBest = wb
				continue
			}
			// candidate → gap (cost gapSwitch)
			if gc := u.cost + gapSwitch; gc < bestCost[gapSlot] {
				bestCost[gapSlot] = gc
				bestPrev[gapSlot] = u.state
			}
			uLen := m.g.edges[u.state].Line.Len()
			// Same-state transition (u == v, cost 0 + optional street travelPen)
			if m.candStamp[u.state] == cEpoch {
				slot := m.candSlot[u.state]
				t := 0.0
				if travel {
					av := ci[slot].arc
					var sd float64
					if av >= u.arc {
						sd = av - u.arc
					} else {
						sd = 2*(u.arc-av) + uLen
					}
					t = travelPen * math.Abs(sd-stepLen)
				}
				if c := u.cost + t; c < bestCost[slot] {
					bestCost[slot] = c
					bestPrev[slot] = u.state
				}
			}
			// Graph transitions u → v along bounded single-source reach list
			remU := uLen - u.arc
			for _, re := range m.reachFrom(u.state) {
				if m.candStamp[re.to] != cEpoch {
					continue
				}
				slot := m.candSlot[re.to]
				var t, viaLen float64
				if turnHere {
					t, viaLen = re.costTurn, re.viaLenTurn
				} else {
					t, viaLen = re.costNoTurn, re.viaLenNoTurn
				}
				if u.cost+t >= bestCost[slot] {
					continue
				}
				unsup := remU + viaLen + ci[slot].arc
				if unsup > reachHere {
					continue
				}
				if travel {
					sd := remU + re.viaLenTurn + ci[slot].arc
					t += travelPen * math.Abs(sd-stepLen)
				}
				if c := u.cost + t; c < bestCost[slot] {
					bestCost[slot] = c
					bestPrev[slot] = u.state
				}
			}
			if ui >= 2 && ui&3 == 3 {
				wb := bestCost[gapSlot]
				for j := 0; j < nci; j++ {
					if bestCost[j] > wb {
						wb = bestCost[j]
					}
				}
				worstBest = wb
			}
		}

		rowPrev := dpPrev[i]
		curCost = curCost[:nci+1]
		for j := 0; j < nci; j++ {
			if !math.IsInf(bestCost[j], 1) {
				curCost[j] = bestCost[j] + ci[j].emit
				rowPrev[j] = int32(bestPrev[j])
			} else {
				curCost[j] = inf
				rowPrev[j] = gapState
			}
		}
		if !math.IsInf(bestCost[gapSlot], 1) {
			curCost[gapSlot] = bestCost[gapSlot] + gapEmit[i]
			rowPrev[gapSlot] = int32(bestPrev[gapSlot])
		} else {
			curCost[gapSlot] = inf
			rowPrev[gapSlot] = gapState
		}
		prevCost, curCost = curCost, prevCost
	}
	m.bestCost = bestCost
	m.bestPrev = bestPrev

	// backtrack (smallest state id wins exact-cost ties — the map
	// iteration here was run-to-run random exactly when a tie could matter)
	last, best := gapState, math.Inf(1)
	for j, cost := range prevCost {
		if s := stateOf(n-1, j); cost < best || (cost == best && s < last) {
			best, last = cost, s
		}
	}
	states := make([]int, n)
	states[n-1] = last
	for i := n - 1; i > 0; i-- {
		slot := len(cands[i])
		if states[i] != gapState {
			for j, c := range cands[i] {
				if c.edge == states[i] {
					slot = j
					break
				}
			}
		}
		states[i-1] = int(dpPrev[i][slot])
	}
	return m.assemble(pat, shape, states, turns, shapeArc)
}

// reachFrom returns every directed edge reachable from u within MaxWalk,
// lazily computed via one single-source bounded Dijkstra (and a second
// reversal-free pass only when u has at least one reversing path).
func (m *matcher) reachFrom(u int) []reachEdge {
	if m.reachBuilt[u] {
		return m.reach[u]
	}
	m.reachBuilt[u] = true
	all, hasRev := m.walkAllFrom(u, m.p.MaxWalk, true)
	if !hasRev {
		m.reach[u] = all
		return all
	}
	fwd, _ := m.walkAllFrom(u, m.p.MaxWalk, false)
	// Map fwd arrivals (typically tiny) onto all's reversing entries.
	fwdIdx := make(map[int]int, len(fwd))
	for i, f := range fwd {
		fwdIdx[f.to] = i
	}
	for i := range all {
		if all[i].costNoTurn != all[i].costTurn { // marked as reversing
			if fi, ok := fwdIdx[all[i].to]; ok {
				all[i].costNoTurn = fwd[fi].costTurn
				all[i].viaLenNoTurn = fwd[fi].viaLenTurn
			} else {
				all[i].costNoTurn = all[i].costTurn + unshapedReversePen
				all[i].viaLenNoTurn = all[i].viaLenTurn
			}
		}
	}
	m.reach[u] = all
	return all
}

// walkAllFrom runs one single-source Pareto-labeled Dijkstra from u bounded by
// maxWalk, recording the exact minimum-cost arrival at every reachable target
// edge v != u. Matches walk(u, v, maxWalk, reverse) for every reachable v.
func (m *matcher) walkAllFrom(u int, maxWalk float64, reverse bool) ([]reachEdge, bool) {
	g, p := m.g, m.p
	ws := &m.ws
	ne := len(g.edges)
	if len(ws.stamp) < ne {
		ws.cost = make([]float64, ne)
		ws.wlen = make([]float64, ne)
		ws.stamp = make([]uint32, ne)
	}
	if len(m.arrStamp) < ne {
		m.arrStamp = make([]uint32, ne)
		m.arrCost = make([]float64, ne)
		m.arrViaLen = make([]float64, ne)
		m.arrRev = make([]bool, ne)
	}
	ws.epoch++
	if ws.epoch == 0 {
		clear(ws.stamp)
		ws.epoch = 1
	}
	epoch := ws.epoch
	m.arrEpoch++
	if m.arrEpoch == 0 {
		clear(m.arrStamp)
		m.arrEpoch = 1
	}
	aEpoch := m.arrEpoch
	m.arrTouched = m.arrTouched[:0]

	ws.arena = append(ws.arena[:0], wlabel{edge: u, prevIdx: -1})
	arena := ws.arena
	ws.pq = append(ws.pq[:0], walkItem{edge: u})
	pq := &ws.pq
	ws.stamp[u], ws.cost[u], ws.wlen[u] = epoch, 0, 0
	for pq.Len() > 0 {
		cur := heap.Pop(pq).(walkItem)
		lab := arena[cur.labelIdx]
		if ws.stamp[lab.edge] == epoch &&
			lab.cost > ws.cost[lab.edge] && lab.walkLen > ws.wlen[lab.edge] {
			continue
		}
		for oi, nx := range g.nodes[g.edges[lab.edge].To].Out {
			uturn := nx == g.rev(lab.edge)
			reverses := g.tipRev[lab.edge][oi]
			if reverses && !reverse {
				continue
			}
			c := lab.cost + g.turn[lab.edge][oi]*p.WTurn
			if uturn {
				c += p.UTurnPen
			}
			rev := lab.reverses || reverses
			// Record arrival at target edge nx (without nx's intermediate cost/len).
			if nx != u {
				if m.arrStamp[nx] != aEpoch {
					m.arrStamp[nx] = aEpoch
					m.arrCost[nx] = c
					m.arrViaLen[nx] = lab.walkLen
					m.arrRev[nx] = rev
					m.arrTouched = append(m.arrTouched, nx)
				} else if c < m.arrCost[nx] {
					m.arrCost[nx] = c
					m.arrViaLen[nx] = lab.walkLen
					m.arrRev[nx] = rev
				}
			}
			// Continue through nx as an intermediate edge.
			el := g.edges[nx].Line.Len()
			wl := lab.walkLen + el
			if wl > maxWalk {
				continue
			}
			ci := c + el*p.WWalk + p.WHop
			if g.isXover[nx] {
				ci += crossoverPen
			}
			if g.isYard[nx] {
				ci += servicePen
			}
			if g.lvl[lab.edge]*g.lvl[nx] < 0 {
				ci += levelJumpPen
			}
			if ws.stamp[nx] == epoch {
				if ci >= ws.cost[nx] && wl >= ws.wlen[nx] {
					continue
				}
				ws.cost[nx] = math.Min(ci, ws.cost[nx])
				ws.wlen[nx] = math.Min(wl, ws.wlen[nx])
			} else {
				ws.stamp[nx], ws.cost[nx], ws.wlen[nx] = epoch, ci, wl
			}
			arena = append(arena, wlabel{edge: nx, prevIdx: cur.labelIdx, cost: ci, walkLen: wl, reverses: rev})
			heap.Push(pq, walkItem{edge: nx, cost: ci, walkLen: wl, labelIdx: len(arena) - 1})
		}
	}
	ws.arena = arena
	if len(m.arrTouched) == 0 {
		return nil, false
	}
	out := make([]reachEdge, len(m.arrTouched))
	hasRev := false
	for i, nx := range m.arrTouched {
		c := m.arrCost[nx]
		vl := m.arrViaLen[nx]
		cNoTurn := c
		if m.arrRev[nx] {
			hasRev = true
			cNoTurn = -1 // sentinel for reachFrom to resolve via fwd pass
		}
		out[i] = reachEdge{
			to:           nx,
			costTurn:     c,
			viaLenTurn:   vl,
			costNoTurn:   cNoTurn,
			viaLenNoTurn: vl,
		}
	}
	return out, hasRev
}

// unshapedReversePen: a walk that changes ends where the shape does not —
// a step across the tip of a switch onto or off yard steel
// (trackGraph.tipRev). A train makes that movement only by stopping and
// changing ends, and where it really does (a stub terminal, a switchback)
// the shape doubles back with it. Where the shape runs straight on, the
// reversal is not something the train did but something the DP bought,
// and the convergence bonus pays any one-off price given a long enough
// shared run — so no calibrated price holds. With the long hook capped
// (see unsupported), PATH's Hoboken–WTC still left the Grove St wye on
// its outer leg and backed down a siding to reach the Newark line's
// track. This is categorical, like barredGap, and sits below it: where
// the steel offers no other way through, a reversal still beats bridging
// usable track.
//
// A U-turn along one piece and a tip between two running tracks are NOT
// reversals here. Both are short, neither leaves the corridor, and
// barring them moved hooks rather than removed them (the F ran 430 m
// down 6 Av and back).
const unshapedReversePen = barredGap / 10

// travelPen: cost per metre that a street step's length differs from the
// shape step it stands for.
const travelPen = 1.0

// streetDist: metres ridden from arc au on edge u to arc av on edge v.
// Backing up along one edge comes out as a long trip, not a short one.
func (m *matcher) streetDist(u int, au float64, v int, av float64) float64 {
	if u == v {
		if av >= au {
			return av - au
		}
		return 2*(au-av) + m.g.edges[u].Line.Len()
	}
	w, ok := m.walks[[2]int{u, v}]
	if !ok || !w.ok {
		return math.Inf(1)
	}
	d := m.g.edges[u].Line.Len() - au + av
	for _, e := range w.via {
		d += m.g.edges[e].Line.Len()
	}
	return d
}

// trans is the cost of moving between states across one sample step.
// turns says whether the shape itself doubles back at this step.
func (m *matcher) trans(u, v int, turns bool) float64 {
	switch {
	case u == v:
		return 0
	case u == gapState && v == gapState:
		return 0
	case u == gapState || v == gapState:
		return m.p.GapSwitch
	}
	w, pen := m.step(u, v, turns)
	if !w.ok {
		return math.Inf(1)
	}
	return w.cost + pen
}

// unsupported is the track one transition rides with no shape under it:
// the rest of u past where the previous sample sat, the walk between, and
// v up to where this sample sits. The walk budget (MaxWalk) caps only the
// intermediate pieces, and states are whole pieces — so a step between two
// long pieces could ride out along one and back along the other for far
// more track than the shape advanced, and the convergence bonus pays for
// it: PATH's Hoboken–WTC left the Grove St wye on its west leg, rode 280 m
// out to the Grove St switch and 280 m back along the main, on one sample
// step. No train covers half a kilometre while its shape covers one step;
// the transition is not expensive, it is unrepresentable.
func (m *matcher) unsupported(u int, uArc float64, v int, vArc float64, turns bool) float64 {
	if u == v || u == gapState || v == gapState {
		return 0
	}
	w, _ := m.step(u, v, turns)
	if !w.ok {
		return 0
	}
	return m.g.edges[u].Line.Len() - uArc + w.viaLen + vArc
}

// step is the walk a transition rides, plus what it costs beyond the
// walk's own price. Where the shape turns back, the cheapest walk rides
// as it is. Elsewhere a walk that reverses yields to the cheapest one
// that does not, and rides — at unshapedReversePen — only when no such
// walk exists. Viterbi prices the transition and assemble splices it
// through this one function, so the two cannot disagree about the steel.
func (m *matcher) step(u, v int, turns bool) (walkRes, float64) {
	k := [2]int{u, v}
	w, ok := m.walks[k]
	if !ok {
		w = m.walk(u, v, m.p.MaxWalk, true)
		m.walks[k] = w
	}
	if turns || !w.ok || !w.reverses {
		return w, 0
	}
	f, ok := m.fwdWalks[k]
	if !ok {
		f = m.walk(u, v, m.p.MaxWalk, false)
		m.fwdWalks[k] = f
	}
	if f.ok {
		return f, 0
	}
	return w, unshapedReversePen
}

// walk finds the cheapest connected walk from directed edge u to directed
// edge v: Dijkstra over directed edges, intermediate lengths + turns
// penalized, capped at maxWalk of intermediate arc. With reverse false the
// walk never steps across the tip of a switch onto or off yard steel
// (trackGraph.tipRev).
func (m *matcher) walk(u, v int, maxWalk float64, reverse bool) walkRes {
	g, p := m.g, m.p
	// Pareto labels: a cheapest-cost path that busts the walk budget must
	// not block a within-budget alternative — keep, per edge, the best cost
	// AND the best (shortest) walk length seen, and expand a label when it
	// improves either. Plain Dijkstra here silently disconnected reachable
	// pairs whenever the cheap path was the long way round. Each label
	// carries its own parent chain — a shared prev map would splice
	// fragments of different paths into broken geometry.
	ws := &m.ws
	if len(ws.stamp) < len(g.edges) {
		ws.cost = make([]float64, len(g.edges))
		ws.wlen = make([]float64, len(g.edges))
		ws.stamp = make([]uint32, len(g.edges))
	}
	ws.epoch++
	if ws.epoch == 0 { // wrapped: stale stamps could alias the new epoch
		clear(ws.stamp)
		ws.epoch = 1
	}
	epoch := ws.epoch
	ws.arena = append(ws.arena[:0], wlabel{edge: u, prevIdx: -1})
	arena := ws.arena
	ws.pq = append(ws.pq[:0], walkItem{edge: u})
	pq := &ws.pq
	ws.stamp[u], ws.cost[u], ws.wlen[u] = epoch, 0, 0
	for pq.Len() > 0 {
		cur := heap.Pop(pq).(walkItem)
		lab := arena[cur.labelIdx]
		if lab.edge == v {
			var via []int
			for li := lab.prevIdx; li >= 0 && arena[li].prevIdx >= 0; li = arena[li].prevIdx {
				via = append(via, arena[li].edge)
			}
			for i, j := 0, len(via)-1; i < j; i, j = i+1, j-1 {
				via[i], via[j] = via[j], via[i]
			}
			ws.arena = arena
			viaLen := 0.0
			for _, e := range via {
				viaLen += g.edges[e].Line.Len()
			}
			return walkRes{cost: lab.cost, via: via, ok: true, viaLen: viaLen, reverses: lab.reverses}
		}
		if ws.stamp[lab.edge] == epoch &&
			lab.cost > ws.cost[lab.edge] && lab.walkLen > ws.wlen[lab.edge] {
			continue
		}
		for oi, nx := range g.nodes[g.edges[lab.edge].To].Out {
			uturn := nx == g.rev(lab.edge)
			reverses := g.tipRev[lab.edge][oi]
			if reverses && !reverse {
				continue
			}
			c := lab.cost + g.turn[lab.edge][oi]*p.WTurn
			wl := lab.walkLen
			if uturn {
				c += p.UTurnPen
			}
			if nx != v {
				el := g.edges[nx].Line.Len()
				c += el*p.WWalk + p.WHop
				if g.isXover[nx] {
					c += crossoverPen
				}
				if g.isYard[nx] {
					c += servicePen
				}
				if g.lvl[lab.edge]*g.lvl[nx] < 0 {
					c += levelJumpPen
				}
				wl += el
				if wl > maxWalk {
					continue
				}
			}
			if ws.stamp[nx] == epoch {
				if c >= ws.cost[nx] && wl >= ws.wlen[nx] {
					continue // dominated
				}
				ws.cost[nx] = math.Min(c, ws.cost[nx])
				ws.wlen[nx] = math.Min(wl, ws.wlen[nx])
			} else {
				ws.stamp[nx], ws.cost[nx], ws.wlen[nx] = epoch, c, wl
			}
			arena = append(arena, wlabel{edge: nx, prevIdx: cur.labelIdx, cost: c, walkLen: wl,
				reverses: lab.reverses || reverses})
			heap.Push(pq, walkItem{edge: nx, cost: c, walkLen: wl, labelIdx: len(arena) - 1})
		}
	}
	ws.arena = arena
	return walkRes{ok: false}
}

type walkItem struct {
	edge     int
	cost     float64
	walkLen  float64
	labelIdx int
}

type walkPQ []walkItem

func (q walkPQ) Len() int           { return len(q) }
func (q walkPQ) Less(a, b int) bool { return q[a].cost < q[b].cost }
func (q walkPQ) Swap(a, b int)      { q[a], q[b] = q[b], q[a] }
func (q *walkPQ) Push(x any)        { *q = append(*q, x.(walkItem)) }
func (q *walkPQ) Pop() any {
	old := *q
	n := len(old)
	x := old[n-1]
	*q = old[:n-1]
	return x
}

// assemble turns the per-sample state sequence into a continuous Path:
// full-edge geometry along the walk, shape geometry across gaps.
func (m *matcher) assemble(pat gtfs.Pattern, shape *geo.Line,
	states []int, turns []bool, shapeArc func(int) float64) (Path, bool) {

	g := m.g
	// A shape made of nothing but chords — one straight line from each
	// station to the next — is a list of stations, not a geometry, and
	// the DP's reading of it is whatever track happens to lie near those
	// lines. Montreal's Yellow line is published as three points; the
	// match took 600 m of the Orange line at Berri and bridged half the
	// river crossing. Such a route is walked station to station instead.
	// (Skeleton: a vertex every half kilometre or less often, on average —
	// a traced line has one every few tens of metres. The Orange line's
	// 30 km are 31 points.)
	if patternLayer(pat.Route.Type) == "rail" && len(shape.Pts) >= 2 {
		if skeleton := shape.Len()/float64(len(shape.Pts)-1) >= skeletonSpacing; skeleton {
			if p, ok := m.walkTermini(pat, shape); ok {
				return p, true
			}
		}
	}
	type event struct {
		edge    int // directed edge, or gapState
		fromArc float64
		toArc   float64
	}
	var events []event
	// last is the DP's own previous state. It is the last event's edge
	// except while a twin is absorbed (below), when the event stays on the
	// track already being ridden and last follows the DP onto the other.
	last := gapState
	for i, s := range states {
		if len(events) > 0 && last == s {
			events[len(events)-1].toArc = shapeArc(i)
			continue
		}
		if len(events) > 0 && s != gapState && last != gapState {
			// splice the connecting walk's intermediate edges
			w, _ := m.step(last, s, turns[i])
			// A walk that opens by reversing over the piece being ridden,
			// to reach a piece that ends where this one does, is the DP
			// changing its mind about which track of a pair it is on —
			// halfway down it. The splice would run the train back to
			// the last crossover and up the other track: Vienna's U2 rode
			// 600 m out of Schottentor, reversed the whole 1.3 km to the
			// crossover and came back up the other side, on the pattern
			// that carries more trips than any other on the line. The
			// ride stays on the track it is on; the twin is absorbed.
			if cur := events[len(events)-1].edge; last == cur && len(w.via) > 0 &&
				w.via[0] == g.rev(cur) &&
				g.nodes[g.edges[cur].To].At.Dist(g.nodes[g.edges[s].To].At) <= 2*bridgeOvershoot {
				events[len(events)-1].toArc = shapeArc(i)
				last = s
				continue
			}
			if want := dbgMatch2; want != "" &&
				want == pat.Route.ID+":"+pat.ShapeID && len(w.via) > 0 {
				wl := 0.0
				for _, e := range w.via {
					wl += g.edges[e].Line.Len()
				}
				if wl > 10_000 {
					at := g.nodes[g.edges[events[len(events)-1].edge].To].At
					println("MEGAWALK", int(shapeArc(i)/1000), "km-arc",
						"len", int(wl/1000), "km at", int(at.X), int(at.Y))
				}
			}
			for _, e := range w.via {
				events = append(events, event{e, shapeArc(i), shapeArc(i)})
			}
		}
		events = append(events, event{s, shapeArc(i), shapeArc(i)})
		last = s
	}
	// PORTOLAN_DBGM2: where exactly did the DP fall to GAP? Arc ranges in
	// km along the shape — the coordinates to aim the next probe at.
	if want := dbgMatch2; want != "" &&
		want == pat.Route.ID+":"+pat.ShapeID {
		for _, ev := range events {
			if ev.edge == gapState {
				println("EVENT gap", int(ev.fromArc), "-", int(ev.toArc))
			} else {
				a := g.nodes[g.edges[ev.edge].From].At
				println("EVENT", g.edges[ev.edge].Way, "dir", ev.edge%2, "len", int(g.edges[ev.edge].Line.Len()),
					"arc", int(ev.fromArc), "-", int(ev.toArc), "from", int(a.X), int(a.Y))
			}
		}
		for _, ev := range events {
			if ev.edge == gapState && ev.toArc-ev.fromArc > 1000 {
				a := shape.AtArc(ev.fromArc)
				b := shape.AtArc(ev.toArc)
				println("GAPRANGE", int(ev.fromArc/1000), "-", int(ev.toArc/1000), "km",
					"from", int(a.X), int(a.Y), "to", int(b.X), int(b.Y))
			}
		}
	}

	// A long chord is where the shape's writer had nothing: one straight
	// line between two points a kilometre or more apart. If the DP could
	// not ride it in one piece — it fell to GAP more than once along it
	// — then the scraps of track it did
	// pick up there are whatever lay near a straight line, not the route,
	// and bridging between them and the chord draws a zigzag (Berlin's
	// S15 to Westhafen, published as a single 2 km line from
	// Hauptbahnhof, came out as five bridges across the yard). The whole
	// chord becomes one gap, and the walk between the track either side
	// of it finds the way the rails actually go.
	{
		arcAt, acc := make([]float64, len(shape.Pts)), 0.0
		for i := 1; i < len(shape.Pts); i++ {
			acc += shape.Pts[i-1].Dist(shape.Pts[i])
			arcAt[i] = acc
		}
		for v := 1; v < len(arcAt); v++ {
			a0, a1 := arcAt[v-1], arcAt[v]
			if a1-a0 <= chordCollapse {
				continue
			}
			lo, hi, gaps := -1, -1, 0
			for k, ev := range events {
				if ev.fromArc < a0-1 || ev.toArc > a1+1 {
					continue
				}
				if lo < 0 {
					lo = k
				}
				hi = k
				if ev.edge == gapState {
					gaps++
				}
			}
			if lo < 0 || gaps < 2 || hi-lo < 2 {
				continue
			}
			merged := event{gapState, events[lo].fromArc, events[hi].toArc}
			events = append(events[:lo], append([]event{merged}, events[hi+1:]...)...)
		}
	}

	// An island of track inside a long off-network stretch is a crossing,
	// not a ride: a diverted streetcar's shape runs streets with no rails
	// and the DP snaps it to whatever it crosses on the way — 48 m of the
	// Queensway's track in the middle of 1.4 km of Lake Shore (Toronto
	// 507), which bent the bridge into a zigzag through it. When the run
	// between two gaps is short and shorter than either gap, the three
	// become one gap and the bridge follows the shape straight through.
	for k := 1; k < len(events); k++ {
		if events[k].edge == gapState || events[k-1].edge != gapState {
			continue
		}
		j := k
		for j < len(events) && events[j].edge != gapState {
			j++
		}
		if j == len(events) {
			break
		}
		before, after := events[k-1], events[j]
		span := after.fromArc - before.toArc
		if span < islandMax && before.toArc-before.fromArc > span && after.toArc-after.fromArc > span {
			merged := event{gapState, before.fromArc, after.toArc}
			events = append(events[:k-1], append([]event{merged}, events[j+1:]...)...)
			k--
		}
	}

	// The same change of mind can be spelled out in the states: the DP
	// puts ONE sample on the reverse of the piece it is riding, and from
	// there walks to the twin. A reversal the shape spends no distance on
	// is not a train turning round. Everything from the reverse leg to the
	// piece that ends beside this one goes, and the ride stays where it
	// is (this is the form Vienna's U2 actually took at Schottentor).
	for k := 0; k+2 < len(events); k++ {
		e := events[k].edge
		if e == gapState || events[k+1].edge != g.rev(e) ||
			events[k+1].toArc-events[k+1].fromArc > 0.25*g.edges[e].Line.Len() {
			continue
		}
		end := g.nodes[g.edges[e].To].At
		for j := k + 2; j < len(events) && j <= k+10; j++ {
			if events[j].edge == gapState || events[j].fromArc-events[k].toArc > 100 {
				break
			}
			if g.nodes[g.edges[events[j].edge].To].At.Dist(end) <= 2*bridgeOvershoot {
				events[k].toArc = events[j].toArc
				events = append(events[:k+1], events[j+1:]...)
				break
			}
		}
	}

	// Leaving a directed edge and coming back to it FURTHER ALONG is not
	// a movement a train can make: a piece runs node to node, and the only
	// way from one point on it to a later one is along it. So when the
	// same edge turns up again downstream and the shape covered about as
	// much ground in between as the piece does, everything between was
	// noise — the shape strayed past Reach for a few samples, or brushed a
	// crossover on the way — and the whole stretch is one ride of the
	// piece. Laid as separate events the piece goes down twice with a
	// chord back to its start between the two: Mexico City's Line 7 is one
	// 11 km piece south of Tacuba, its shape drifts off it for a few
	// samples at Constituyentes, and the line drew 40 km for an 18 km
	// route with a ruler-straight return up the middle; Toronto's Line 1
	// did the same through Wilson on every one of its patterns.
	for k := 0; k+2 < len(events); k++ {
		if events[k].edge == gapState || events[k+1].edge != gapState {
			continue
		}
		L := g.edges[events[k].edge].Line
		off, _ := L.ProjectArc(shape.AtArc(events[k].toArc))
		for j := k + 2; j < len(events); j++ {
			span := events[j].fromArc - events[k].toArc
			if span > L.Len()-off+sameEdgeSlack {
				break
			}
			if events[j].edge != events[k].edge {
				continue
			}
			on, _ := L.ProjectArc(shape.AtArc(events[j].fromArc))
			if on >= off && span < on-off+sameEdgeSlack {
				events[k].toArc = events[j].toArc
				events = append(events[:k+1], events[j+1:]...)
				k--
			}
			break
		}
	}

	// And when the chord is the WHOLE route — a shape of two points, one
	// at each terminus — there is no track either side to walk between.
	// The termini themselves are the anchors: the track at one end, of a
	// class the route rides, walked to the track at the other.
	if len(events) == 1 && events[0].edge == gapState && patternLayer(pat.Route.Type) == "rail" {
		if p, ok := m.walkTermini(pat, shape); ok {
			return p, true
		}
	}

	if patternLayer(pat.Route.Type) == "seaway" {
		return m.assembleSea(pat, shape, len(events), func(i int) (int, float64, float64) {
			return events[i].edge, events[i].fromArc, events[i].toArc
		})
	}

	var pts []geo.Pt
	var wayIDs []string
	var steps []PathStep
	appendPts := func(seg []geo.Pt) {
		for _, q := range seg {
			if len(pts) > 0 && pts[len(pts)-1].Dist(q) < 1e-9 {
				continue
			}
			pts = append(pts, q)
		}
	}
	// marks[k] is len(pts) before step k was appended, so a step can be
	// taken back out; skip is an event already folded into a bridge.
	var marks []int
	skip := -1
	// evStep[i] is len(steps) when event i was reached, so everything laid
	// from event j on can be taken back out.
	evStep := make([]int, len(events))
	for i, ev := range events {
		evStep[i] = len(steps)
		if i == skip {
			continue
		}
		if ev.edge == gapState {
			// A gap flanked by two on-track states gets ONE more chance to
			// ride real track: a walk bounded by the GAP'S OWN ARC (that is
			// when a long connector detour is physically real — the strict
			// per-sample MaxWalk stays strict everywhere else; a global
			// raise let the DP take absurd 1.5 km detours between 20 m
			// samples and broke corridors elsewhere).
			if i > 0 && i < len(events)-1 &&
				events[i-1].edge != gapState && events[i+1].edge != gapState {
				// connectors wander several times the chord (the Chrystie
				// link needs 740 m of arc for a 154 m gap) — the budget is
				// generous HERE ONLY, where the flanking states are already
				// committed and the worst case is a bad detour replacing a
				// shape chord
				gapArc := ev.toArc - ev.fromArc
				// the walk must cover the physical distance between the
				// committed anchors, which can far exceed the shape arc the
				// DP spent in GAP (a 3-sample gap can sit between anchors a
				// station apart) — budget on whichever is larger
				anchorDist := g.nodes[g.edges[events[i-1].edge].To].At.
					Dist(g.nodes[g.edges[events[i+1].edge].From].At)
				budget := math.Max(m.p.MaxWalk, 4*math.Max(gapArc, anchorDist)+400)
				if patternLayer(pat.Route.Type) == "street" {
					// a bus shape is a survey of the street ridden: a
					// walk much longer than the gap is a U-turn loop
					// through an interchange, not the bus's route, and
					// the shape itself draws the gap better
					budget = 1.3*math.Max(gapArc, anchorDist) + 60
				}
				// GAP has no memory, so the DP can come out of one on the
				// OTHER track of the pair it went in on, partway down it.
				// When the far piece runs right beside the end of the near
				// one, that is all that happened — and the far piece has
				// already been ridden, on its twin, up to that point. Laid
				// whole it starts again from its own beginning: FGC's
				// Llobregat trains rode one track round the S-curve at
				// Gornal, hopped to the other in a 120 m gap, and were
				// sent 1.3 km straight back across the curve to ride it a
				// second time. Only what is left of the far piece past
				// the hop is laid.
				// (A hop in the middle of two long pieces is left to the
				// walk below: laying half a piece means laying it as a
				// bridge, and that is no way to draw kilometres of track.)
				{
					prev, next := events[i-1].edge, events[i+1].edge
					isMate := func(of int, atEnd bool, want int) bool {
						for _, e := range m.mates(of, atEnd) {
							if e == want {
								return true
							}
						}
						return false
					}
					if isMate(prev, true, next) {
						L := g.edges[next].Line
						pa, _ := L.ProjectArc(g.nodes[g.edges[prev].To].At)
						if L.Len()-pa <= bridgeOvershoot {
							skip = i + 1 // nothing of it left to ride
							continue
						}
						if pa <= bridgeOvershoot {
							continue // a sidestep at the node; ride it whole
						}
					}
					// and the mirror: the NEAR piece runs beside the start
					// of the far one, so it was ridden only up to there —
					// laid whole it overshoots to its own end and the far
					// piece then starts back where the hop was
					if n := len(steps); n > 0 && steps[n-1].Piece == g.edges[prev].Piece &&
						isMate(next, false, prev) {
						L := g.edges[prev].Line
						pa, _ := L.ProjectArc(g.nodes[g.edges[next].From].At)
						if pa <= bridgeOvershoot {
							pts = pts[:marks[n-1]]
							steps, wayIDs, marks = steps[:n-1], wayIDs[:n-1], marks[:n-1]
							continue
						}
						if L.Len()-pa <= bridgeOvershoot {
							continue
						}
					}
				}
				w := m.walk(events[i-1].edge, events[i+1].edge, budget, true)
				if !w.ok {
					// GAP has no memory: the DP may leave one track of a
					// pair and come back on the other, and twin tubes with
					// no crossover between them cannot be walked from one
					// to the other at any budget. So the walk is tried once
					// more from the track running beside the near anchor,
					// then to the one beside the far anchor. The path steps
					// a track's width sideways there instead of drawing the
					// gap as a chord — FGC's shape cuts the corner of the
					// S-curve at Gornal 60 m off its tunnel, and all twenty
					// Llobregat patterns chorded 1.3 km across it.
					prev, next := events[i-1].edge, events[i+1].edge
					for _, e := range m.mates(prev, true) {
						if w = m.walk(e, next, budget, true); w.ok {
							break
						}
					}
					if !w.ok {
						for _, e := range m.mates(next, false) {
							if w = m.walk(prev, e, budget, true); w.ok {
								break
							}
						}
					}
				}
				// The same amnesia shows when the walk SUCCEEDS: come back
				// on the wrong track of a pair and the only way across is
				// the next crossover, which can be a kilometre up another
				// line — Santiago's Line 4 left the Vicuña Mackenna curve,
				// ran 950 m up the 4A to a crossover and came back, an
				// out-and-back spur on a through line. A walk that much
				// longer than the gap it fills is retried from the mates,
				// and the shortest way through wins.
				if w.ok {
					viaLen := func(r walkRes) float64 {
						l := 0.0
						for _, e := range r.via {
							l += g.edges[e].Line.Len()
						}
						return l
					}
					if base := viaLen(w); base > anchorDist+walkDetour {
						prev, next := events[i-1].edge, events[i+1].edge
						best := base
						try := func(a, b int) {
							if r := m.walk(a, b, budget, true); r.ok {
								if l := viaLen(r); l < best-walkDetour {
									w, best = r, l
								}
							}
						}
						for _, e := range m.mates(next, false) {
							try(prev, e)
						}
						for _, e := range m.mates(prev, true) {
							try(e, next)
						}
						if dbgMatch {
							a := g.nodes[g.edges[prev].To].At
							println("MWALK long", pat.Route.ID, pat.ShapeID, int(anchorDist),
								"m anchors", int(base), "m walked ->", int(best),
								"at", int(a.X), int(a.Y))
						}
					}
				}
				if !w.ok && dbgMatch {
					a := g.nodes[g.edges[events[i-1].edge].To].At
					b := g.nodes[g.edges[events[i+1].edge].From].At
					println("MWALK fail", pat.Route.ID, pat.ShapeID,
						int(anchorDist), "m anchors",
						int(a.X), int(a.Y), "->", int(b.X), int(b.Y))
				}
				if w.ok {
					// A walk that ends by running the next piece BACKWARDS
					// to reach its start has found an out-and-back, not a
					// connection: the gap's far side was committed to a
					// piece the train only passes the end of. On a sparse
					// chord the straight line beside a curve reads better
					// than the curve itself — Santiago's Line 4 came round
					// the Vicuña Mackenna curve, was sent 1.1 km up the
					// straight to ride it back down, and drew a spur up
					// another line. The reversed leg and the piece it was
					// run for both come out; the path carries on from the
					// node they shared. The same at the near side, when the
					// walk opens by reversing over the piece just ridden.
					if n := len(w.via); n > 0 && w.via[n-1] == g.rev(events[i+1].edge) {
						w.via = w.via[:n-1]
						skip = i + 1
					}
					if n := len(steps); len(w.via) > 0 && n > 0 &&
						w.via[0] == g.rev(events[i-1].edge) &&
						steps[n-1].Piece == g.edges[events[i-1].edge].Piece {
						pts = pts[:marks[n-1]]
						steps, wayIDs, marks = steps[:n-1], wayIDs[:n-1], marks[:n-1]
						w.via = w.via[1:]
					}
					for _, e := range w.via {
						piece := g.edges[e].Piece
						if m.usedBy[piece] == nil {
							m.usedBy[piece] = map[string]bool{}
							m.usedColor[piece] = map[string]bool{}
						}
						m.usedBy[piece][pat.Route.ID] = true
						m.usedColor[piece][pat.Route.Color] = true
						marks = append(marks, len(pts))
						appendPts(g.edges[e].Line.Pts)
						wayIDs = append(wayIDs, g.pieceToken(piece))
						steps = append(steps, PathStep{Piece: piece, Rev: e%2 == 1})
					}
					continue
				}
			}
			// A long trackless stretch on a TRAM route is a bus (below).
			// Before leaving it undrawn, look for the tram's own way
			// round: the walk from this gap's near anchor has already
			// failed, but the match may have been drawn off the route a
			// piece or two earlier — Toronto's 507 shuttle leaves Humber
			// Loop beside a 900 m spur, the match rode the spur to its
			// dead end, and no walk leaves a dead end. Walked from the
			// pieces before it, the loop connects straight to Lake Shore
			// by the track the streetcar really uses; the spur comes out.
			if mode.Of(pat.Route.Type) == mode.Tram && ev.toArc-ev.fromArc > tramBridgeMax &&
				i > 1 && i < len(events)-1 && events[i+1].edge != gapState && i-1 != skip {
				done := false
				for j := i - 2; j >= 0 && j >= i-5 && !done; j-- {
					if events[j].edge == gapState || j == skip {
						break
					}
					span := ev.toArc - events[j].toArc
					w := m.walk(events[j].edge, events[i+1].edge, 2*span+400, true)
					if !w.ok || w.viaLen > 2*span+400 || evStep[j+1] > len(steps) {
						continue
					}
					if n := evStep[j+1]; n < len(steps) {
						pts = pts[:marks[n]]
						steps, wayIDs, marks = steps[:n], wayIDs[:n], marks[:n]
					}
					for _, e := range w.via {
						piece := g.edges[e].Piece
						if m.usedBy[piece] == nil {
							m.usedBy[piece] = map[string]bool{}
							m.usedColor[piece] = map[string]bool{}
						}
						m.usedBy[piece][pat.Route.ID] = true
						m.usedColor[piece][pat.Route.Color] = true
						marks = append(marks, len(pts))
						appendPts(g.edges[e].Line.Pts)
						wayIDs = append(wayIDs, g.pieceToken(piece))
						steps = append(steps, PathStep{Piece: piece, Rev: e%2 == 1})
					}
					done = true
				}
				if done {
					continue
				}
			}
			// A gap that OPENS or CLOSES the route has no second anchor
			// to walk between, so it was always bridged — and a shape
			// that starts with one long chord out of its terminus is
			// exactly where the long-chord rule leaves no candidates:
			// every FGC Llobregat train left Plaça d'Espanya on 1.1 km of
			// straight line over the tunnel it runs in. The terminus end
			// of the gap is its anchor: the track there, of a class the
			// route rides, walked to the committed piece at the other
			// end. Taken only when the walk is about as long as the gap.
			if gapArc := ev.toArc - ev.fromArc; gapArc >= termWalkMin && len(events) > 1 &&
				(i == 0 || i == len(events)-1) {
				first := i == 0
				other := i - 1
				at := shape.AtArc(ev.toArc)
				if first {
					other = 1
					at = shape.AtArc(ev.fromArc)
				}
				if far := events[other].edge; far != gapState {
					layer := patternLayer(pat.Route.Type)
					budget := 1.5*gapArc + 300
					var best walkRes
					bestEdge, bestLen := -1, math.Inf(1)
					m.g.grid.Near(at, m.p.Reach, func(piece int) {
						if wayRailClass != nil {
							cls := wayRailClass[g.edges[2*piece].Way]
							if wayLayer(cls) != layer || !m.compat(pat, cls) {
								return
							}
						}
						if g.isYard[2*piece] || piece == g.edges[far].Piece {
							return
						}
						if _, d := g.pieces[piece].ProjectArc(at); d > m.p.Reach {
							return
						}
						for dir := 0; dir <= 1; dir++ {
							e := 2*piece + dir
							var w walkRes
							if first {
								w = m.walk(e, far, budget, false)
							} else {
								w = m.walk(far, e, budget, false)
							}
							l := w.viaLen + g.edges[e].Line.Len()
							if w.ok && l <= budget+g.edges[e].Line.Len() && l < bestLen {
								best, bestEdge, bestLen = w, e, l
							}
						}
					})
					if bestEdge >= 0 {
						lay := func(e int) {
							piece := g.edges[e].Piece
							if m.usedBy[piece] == nil {
								m.usedBy[piece] = map[string]bool{}
								m.usedColor[piece] = map[string]bool{}
							}
							m.usedBy[piece][pat.Route.ID] = true
							m.usedColor[piece][pat.Route.Color] = true
							marks = append(marks, len(pts))
							appendPts(g.edges[e].Line.Pts)
							wayIDs = append(wayIDs, g.pieceToken(piece))
							steps = append(steps, PathStep{Piece: piece, Rev: e%2 == 1})
						}
						if first {
							lay(bestEdge)
						}
						for _, e := range best.via {
							lay(e)
						}
						if !first {
							lay(bestEdge)
						}
						continue
					}
				}
			}
			// anchor the bridge at the adjacent graph nodes so the walk
			// stays continuous through the gap — a bridge between two edges
			// is NEVER dropped, however short (dropping one disconnects the
			// network exactly where OSM is broken)
			// The bridge is laid in up to three steps: what was ridden of
			// the piece before (real track, part of a piece), the bridge
			// proper along the shape, and what is ridden of the piece
			// after. Only the middle one is a bridge — the other two are
			// track and say so (OnTrack), so they are neither drawn dashed
			// nor counted against the match.
			gp := []geo.Pt{}
			var head, tail []geo.Pt
			tailOnTrack := false
			flanked := i > 0 && i < len(events)-1 &&
				events[i-1].edge != gapState && events[i+1].edge != gapState
			if i > 0 && i-1 == skip {
				// the piece before was folded into the last bridge, which
				// already ends where the shape leaves it
			} else if i > 0 && events[i-1].edge != gapState {
				// The shape can leave its track in the middle of a piece: a
				// streetcar diverted round a closure turns off halfway down a
				// block-long edge. Bridging from the piece's far node then
				// rides the whole piece past the turn and chords back to the
				// shape (Toronto's 506 ran 1.2 km up Church St and cut back
				// across the blocks). When the piece overshoots the leave
				// point that far, the bridge takes over AT the leave point
				// and the piece comes back out of the path.
				L := g.edges[events[i-1].edge].Line
				at, _ := L.ProjectArc(shape.AtArc(ev.fromArc))
				if n := len(steps); flanked && L.Len()-at > bridgeOvershoot && n > 0 &&
					steps[n-1].Piece == g.edges[events[i-1].edge].Piece {
					pts = pts[:marks[n-1]]
					steps, wayIDs, marks = steps[:n-1], wayIDs[:n-1], marks[:n-1]
					if at > 1 {
						head = bundle.SubLine(L, 0, at).Pts
						gp = append(gp, head[len(head)-1])
					} else {
						gp = append(gp, L.Pts[0])
					}
				} else {
					gp = append(gp, g.nodes[g.edges[events[i-1].edge].To].At)
				}
			}
			for _, q := range bundle.SubLine(shape, ev.fromArc, ev.toArc).Pts {
				if len(gp) == 0 || gp[len(gp)-1].Dist(q) > 1e-9 {
					gp = append(gp, q)
				}
			}
			if i < len(events)-1 && events[i+1].edge != gapState {
				// and the same on the way back on: join the next piece where
				// the shape meets it, not at its near node
				L := g.edges[events[i+1].edge].Line
				at, _ := L.ProjectArc(shape.AtArc(ev.toArc))
				if flanked && at > bridgeOvershoot {
					end := L.Len()
					if i+2 < len(events) && events[i+2].edge == gapState {
						// straight back off again: ride it only as far as
						// the shape does
						if e, _ := L.ProjectArc(shape.AtArc(events[i+2].fromArc)); e > at {
							end = e
						}
					}
					if end-at > 1 {
						tail = bundle.SubLine(L, at, end).Pts
						tailOnTrack = true
					} else {
						tail = []geo.Pt{L.Pts[len(L.Pts)-1]}
					}
					skip = i + 1
				} else {
					tail = []geo.Pt{g.nodes[g.edges[events[i+1].edge].From].At}
				}
				if q := tail[0]; len(gp) == 0 || gp[len(gp)-1].Dist(q) > 1e-9 {
					gp = append(gp, q)
				}
				if !tailOnTrack {
					tail = nil
				}
			}
			lay := func(seg []geo.Pt, onTrack bool) {
				if len(seg) < 2 || geo.NewLine(seg).Len() < 0.5 {
					return
				}
				marks = append(marks, len(pts))
				appendPts(seg)
				wayIDs = append(wayIDs, "gap")
				steps = append(steps, PathStep{Piece: -1, Gap: geo.NewLine(seg), OnTrack: onTrack})
			}
			lay(head, true)
			// A tram cannot run where there are no rails, so a long bridge
			// on a tram route is not a hole in the map — it is the agency
			// publishing a replacement bus under the streetcar's number
			// (Toronto's 507 leaves Humber Loop along The Queensway and
			// Park Lawn Road, 1.9 km of street, to rejoin its own track on
			// Lake Shore). The route is drawn where it rides its rails
			// and left undrawn in between, not as a tramway down a road.
			if !(mode.Of(pat.Route.Type) == mode.Tram && geo.NewLine(gp).Len() > tramBridgeMax && len(gp) >= 2) {
				lay(gp, false) // a start/end-of-route stub with no real extent lays nothing
			}
			lay(tail, true)
			continue
		}
		// The route's first and last pieces are laid whole, so the path
		// runs on past each terminus to the next junction, and the
		// terminal-cut pass pulls it back to the stop — when the overrun
		// is under 600 m, which is all tail track ever is. Where the next
		// junction is kilometres away there is nothing to pull it back:
		// Mexico City's Toluca train ends at Santa Fe, the one way under
		// it runs on 8 km to Observatorio, and the line was drawn there
		// with full service. Past termOverrun the piece is laid only as
		// far as the shape goes.
		if i == 0 || i == len(events)-1 {
			L := g.edges[ev.edge].Line
			a, b := 0.0, L.Len()
			if i == 0 {
				if at, _ := L.ProjectArc(shape.Pts[0]); at > termOverrun {
					a = at
				}
			}
			if i == len(events)-1 {
				if at, _ := L.ProjectArc(shape.Pts[len(shape.Pts)-1]); L.Len()-at > termOverrun {
					b = at
				}
			}
			if (a > 0 || b < L.Len()) && b-a > 1 {
				seg := bundle.SubLine(L, a, b).Pts
				marks = append(marks, len(pts))
				appendPts(seg)
				wayIDs = append(wayIDs, "gap")
				steps = append(steps, PathStep{Piece: -1, Gap: geo.NewLine(seg), OnTrack: true})
				continue
			}
		}
		piece := g.edges[ev.edge].Piece
		if m.usedBy[piece] == nil {
			m.usedBy[piece] = map[string]bool{}
			m.usedColor[piece] = map[string]bool{}
		}
		m.usedBy[piece][pat.Route.ID] = true
		m.usedColor[piece][pat.Route.Color] = true
		marks = append(marks, len(pts))
		appendPts(g.edges[ev.edge].Line.Pts)
		wayIDs = append(wayIDs, g.pieceToken(g.edges[ev.edge].Piece))
		steps = append(steps, PathStep{
			Piece: g.edges[ev.edge].Piece, Rev: ev.edge%2 == 1,
		})
	}
	if len(pts) < 2 {
		return Path{}, false
	}
	return Path{Pattern: pat, Line: geo.NewLine(pts), WayIDs: wayIDs, Steps: steps}, true
}

// assembleSea lays a ferry. A ferry lane is not track: OSM draws one way
// per crossing, tens of kilometres long, and lanes cross each other in a
// harbour without sharing a node — so there are no junctions to cut them
// into pieces, and a boat that follows a lane for a kilometre out of the
// dock would otherwise be handed the whole lane, then walked back across
// the lane network to wherever its shape went next. Boston's Lynn ferry,
// 24 km on the water, was laid as 279 km of zigzag over every lane in the
// harbour. Here a lane is ridden only as far as the shape rides it, and
// open water between lanes is the shape itself — a boat needs no
// connecting track.
func (m *matcher) assembleSea(pat gtfs.Pattern, shape *geo.Line, n int,
	ev func(int) (edge int, fromArc, toArc float64)) (Path, bool) {

	// seaTaper: a lane and a sparse shape can sit hundreds of metres apart
	// where one hands over to the other (reach widens with the shape's
	// chord). Stepping straight across draws a stair in open water, so the
	// lane is given up this many times the offset early and the handover
	// is a slant. seaMinRide: less lane than this is a crossing, not a ride.
	const seaTaper = 3.0
	const seaMinRide = 200.0

	g := m.g
	var pts []geo.Pt
	var wayIDs []string
	var steps []PathStep
	appendPts := func(dst []geo.Pt, seg []geo.Pt) []geo.Pt {
		for _, q := range seg {
			if len(dst) > 0 && dst[len(dst)-1].Dist(q) < 1e-9 {
				continue
			}
			dst = append(dst, q)
		}
		return dst
	}
	// open water accumulates into ONE bridge between ridden lanes, so the
	// slants between a lane's end and the shape are part of the line
	var water []geo.Pt
	flush := func() {
		if len(water) >= 2 && geo.NewLine(water).Len() >= 0.5 {
			pts = appendPts(pts, water)
			wayIDs = append(wayIDs, "gap")
			steps = append(steps, PathStep{Piece: -1, Gap: geo.NewLine(water)})
		}
		water = nil
	}
	isGap := func(i int) bool {
		if i < 0 || i >= n {
			return true
		}
		e, _, _ := ev(i)
		return e == gapState
	}
	for i := 0; i < n; i++ {
		e, fromArc, toArc := ev(i)
		if e == gapState {
			water = appendPts(water, bundle.SubLine(shape, fromArc, toArc).Pts)
			continue
		}
		L := g.edges[e].Line
		a, b := 0.0, L.Len()
		// a lane runs to its end only where the boat goes straight on to
		// the next lane; beside open water it stops where the shape does
		// (the taper is for handovers in open water — at the dock the
		// lane simply starts where the route does)
		if isGap(i - 1) {
			var d float64
			a, d = L.ProjectArc(shape.AtArc(fromArc))
			if i > 0 {
				a += seaTaper * d
			}
		}
		if isGap(i + 1) {
			var d float64
			b, d = L.ProjectArc(shape.AtArc(toArc))
			if i < n-1 {
				b -= seaTaper * d
			}
		}
		if a <= bridgeOvershoot && L.Len()-b <= bridgeOvershoot {
			piece := g.edges[e].Piece
			if m.usedBy[piece] == nil {
				m.usedBy[piece] = map[string]bool{}
				m.usedColor[piece] = map[string]bool{}
			}
			m.usedBy[piece][pat.Route.ID] = true
			m.usedColor[piece][pat.Route.Color] = true
			if len(water) > 0 {
				water = appendPts(water, L.Pts[:1])
			}
			flush()
			pts = appendPts(pts, L.Pts)
			wayIDs = append(wayIDs, g.pieceToken(piece))
			steps = append(steps, PathStep{Piece: piece, Rev: e%2 == 1})
			water = []geo.Pt{L.Pts[len(L.Pts)-1]}
			continue
		}
		if b-a >= seaMinRide {
			water = appendPts(water, bundle.SubLine(L, a, b).Pts)
		} else {
			// touched, not ridden: the shape carries the boat past it
			water = appendPts(water, bundle.SubLine(shape, fromArc, toArc).Pts)
		}
	}
	flush()
	if len(pts) < 2 {
		return Path{}, false
	}
	return Path{Pattern: pat, Line: geo.NewLine(pts), WayIDs: wayIDs, Steps: steps}, true
}

// walkTermini lays a route whose shape says nothing but where its stations
// are: the shortest walk over the graph from running track at the first
// point to running track at the next, and on from there to each point
// after. Refused when a leg has no walk under three times its straight
// line (plus slack) — beyond that it is a guess, and the bridge along
// the shape is the honest drawing.
func (m *matcher) walkTermini(pat gtfs.Pattern, shape *geo.Line) (Path, bool) {
	g := m.g
	// a station's point is its concourse, not its platform: a deep
	// interchange puts it a couple of hundred metres from the line
	const stationReach = 250.0
	near := func(at geo.Pt) []int {
		var out []int
		g.grid.Near(at, stationReach, func(piece int) {
			if wayRailClass != nil {
				cls := wayRailClass[g.edges[2*piece].Way]
				if wayLayer(cls) != "rail" || !m.compat(pat, cls) {
					return
				}
			}
			if g.isYard[2*piece] {
				return
			}
			if _, d := g.pieces[piece].ProjectArc(at); d <= stationReach {
				out = append(out, piece)
			}
		})
		sort.Ints(out)
		return out
	}
	var chain []int
	// first leg: every pairing of track at the two ends, either way round
	{
		a, b := shape.Pts[0], shape.Pts[1]
		budget := 3*a.Dist(b) + 500
		bestLen := math.Inf(1)
		for _, pa := range near(a) {
			for _, pb := range near(b) {
				if pa == pb {
					// one piece under both stations: ride it the way
					// that runs from the first to the second
					L := g.pieces[pa]
					ia, _ := L.ProjectArc(a)
					ib, _ := L.ProjectArc(b)
					e := 2 * pa
					if ib < ia {
						e++
					}
					if l := L.Len(); l < bestLen && l <= budget+2*stationReach {
						bestLen = l
						chain = []int{e}
					}
					continue
				}
				for d := 0; d < 4; d++ {
					ea, eb := 2*pa+d&1, 2*pb+d>>1
					w := m.walk(ea, eb, budget, false)
					if !w.ok || w.viaLen > budget {
						continue
					}
					if l := w.viaLen + g.edges[ea].Line.Len() + g.edges[eb].Line.Len(); l < bestLen {
						bestLen = l
						chain = append(append([]int{ea}, w.via...), eb)
					}
				}
			}
		}
		if chain == nil {
			return Path{}, false
		}
	}
	// each further leg carries on from the edge the last one ended on
	for k := 2; k < len(shape.Pts); k++ {
		last := chain[len(chain)-1]
		budget := 3*shape.Pts[k-1].Dist(shape.Pts[k]) + 500
		var leg []int
		bestLen := math.Inf(1)
		onLast := false
		for _, pb := range near(shape.Pts[k]) {
			if pb == g.edges[last].Piece {
				onLast = true // the piece already ridden reaches this station too
			}
		}
		if onLast {
			continue
		}
		for _, pb := range near(shape.Pts[k]) {
			for d := 0; d < 2; d++ {
				eb := 2*pb + d
				if eb == last || eb == g.rev(last) {
					continue
				}
				w := m.walk(last, eb, budget, false)
				if !w.ok || w.viaLen > budget {
					continue
				}
				if l := w.viaLen + g.edges[eb].Line.Len(); l < bestLen {
					bestLen = l
					leg = append(append([]int{}, w.via...), eb)
				}
			}
		}
		if leg == nil {
			return Path{}, false
		}
		chain = append(chain, leg...)
	}
	best := chain
	var pts []geo.Pt
	var wayIDs []string
	var steps []PathStep
	for k, e := range best {
		// the end pieces stop at the termini when they overrun them far
		// (as in assemble; the terminal-cut pass handles the rest)
		if k == 0 || k == len(best)-1 {
			L := g.edges[e].Line
			a, b := 0.0, L.Len()
			if k == 0 {
				if at, _ := L.ProjectArc(shape.Pts[0]); at > termOverrun {
					a = at
				}
			}
			if k == len(best)-1 {
				if at, _ := L.ProjectArc(shape.Pts[len(shape.Pts)-1]); L.Len()-at > termOverrun {
					b = at
				}
			}
			if (a > 0 || b < L.Len()) && b-a > 1 {
				seg := bundle.SubLine(L, a, b).Pts
				for _, q := range seg {
					if len(pts) == 0 || pts[len(pts)-1].Dist(q) >= 1e-9 {
						pts = append(pts, q)
					}
				}
				wayIDs = append(wayIDs, "gap")
				steps = append(steps, PathStep{Piece: -1, Gap: geo.NewLine(seg), OnTrack: true})
				continue
			}
		}
		piece := g.edges[e].Piece
		if m.usedBy[piece] == nil {
			m.usedBy[piece] = map[string]bool{}
			m.usedColor[piece] = map[string]bool{}
		}
		m.usedBy[piece][pat.Route.ID] = true
		m.usedColor[piece][pat.Route.Color] = true
		for _, q := range g.edges[e].Line.Pts {
			if len(pts) == 0 || pts[len(pts)-1].Dist(q) >= 1e-9 {
				pts = append(pts, q)
			}
		}
		wayIDs = append(wayIDs, g.pieceToken(piece))
		steps = append(steps, PathStep{Piece: piece, Rev: e%2 == 1})
	}
	if len(pts) < 2 {
		return Path{}, false
	}
	return Path{Pattern: pat, Line: geo.NewLine(pts), WayIDs: wayIDs, Steps: steps}, true
}
