package geo

import (
	"math"
	"sync"
)

// Grid is a uniform spatial hash over line segments — the only index the
// pipeline needs (cities fit in memory as vectors; no R-tree, no raster).
// For city-scale extents (≤ 2M cells) it packs cells into a flat 2D CSR array
// for O(1) array-indexed lookup without map hashing; continental extents keep
// the sparse map.
type Grid struct {
	cell  float64
	cells map[uint64][]segRef
	lines []*Line
	// Flat 2D CSR representation when flat == true
	flat           bool
	minX, minY     int
	nx, ny         int
	cellStart      []int32 // len = nx*ny + 1
	flatRefs       []segRef
}

type segRef struct{ line, seg int }

// NewGrid indexes every segment of every line at the given cell size
// (choose ≥ the largest query reach, typically 32–64 m).
func NewGrid(lines []*Line, cell float64) *Grid {
	g := &Grid{cell: cell, cells: map[uint64][]segRef{}, lines: lines}
	minX, minY := 1<<30, 1<<30
	maxX, maxY := -(1 << 30), -(1 << 30)
	totalRefs := 0
	for li, l := range lines {
		for si := 1; si < len(l.Pts); si++ {
			a, b := l.Pts[si-1], l.Pts[si]
			g.eachCell(a, b, func(c [2]int) {
				k := packCell(c[0], c[1])
				g.cells[k] = append(g.cells[k], segRef{li, si})
				if c[0] < minX {
					minX = c[0]
				}
				if c[0] > maxX {
					maxX = c[0]
				}
				if c[1] < minY {
					minY = c[1]
				}
				if c[1] > maxY {
					maxY = c[1]
				}
				totalRefs++
			})
		}
	}
	if totalRefs > 0 {
		nx := maxX - minX + 1
		ny := maxY - minY + 1
		if nx > 0 && ny > 0 && int64(nx)*int64(ny) <= 2_000_000 {
			nc := nx * ny
			counts := make([]int32, nc+1)
			for k, refs := range g.cells {
				cx := int(int32(k >> 32))
				cy := int(int32(k))
				counts[(cy-minY)*nx+(cx-minX)+1] = int32(len(refs))
			}
			for i := 1; i <= nc; i++ {
				counts[i] += counts[i-1]
			}
			flatRefs := make([]segRef, totalRefs)
			for k, refs := range g.cells {
				cx := int(int32(k >> 32))
				cy := int(int32(k))
				off := counts[(cy-minY)*nx+(cx-minX)]
				copy(flatRefs[off:], refs)
			}
			g.flat = true
			g.minX, g.minY = minX, minY
			g.nx, g.ny = nx, ny
			g.cellStart = counts
			g.flatRefs = flatRefs
			g.cells = nil // release map memory
		}
	}
	return g
}

func (g *Grid) cellRefs(cx, cy int) []segRef {
	if g.flat {
		ix := cx - g.minX
		iy := cy - g.minY
		if ix < 0 || ix >= g.nx || iy < 0 || iy >= g.ny {
			return nil
		}
		idx := iy*g.nx + ix
		s, e := g.cellStart[idx], g.cellStart[idx+1]
		if s == e {
			return nil
		}
		return g.flatRefs[s:e]
	}
	return g.cells[packCell(cx, cy)]
}

// packCell folds a cell coordinate into one map key: hashing a uint64 is
// materially cheaper than hashing a 16-byte [2]int, and Near does up to 49
// lookups per call.
func packCell(x, y int) uint64 {
	return uint64(uint32(x))<<32 | uint64(uint32(y))
}

func (g *Grid) key(p Pt) [2]int {
	return [2]int{int(math.Floor(p.X / g.cell)), int(math.Floor(p.Y / g.cell))}
}

func (g *Grid) eachCell(a, b Pt, fn func([2]int)) {
	eachSegCell(a, b, g.cell, fn)
}

// eachSegCell visits the cells a segment is indexed under. Short spans use
// the exact endpoint rectangle — its cell ORDER is load-bearing (see Near)
// and city geometry never exceeds it, so every existing build is
// byte-identical. Long spans walk ALONG the segment instead: the rectangle
// between the endpoints of a km-long diagonal is quadratic in its length
// (a 50 km segment at 64 m cells is 600k cells), and simplified intercity
// shapes produced exactly that — gigabytes of live index for geometry that
// only ever touches a thin band of cells.
func eachSegCell(a, b Pt, cell float64, fn func([2]int)) {
	key := func(p Pt) [2]int {
		return [2]int{int(math.Floor(p.X / cell)), int(math.Floor(p.Y / cell))}
	}
	ka, kb := key(a), key(b)
	x0, x1 := min(ka[0], kb[0]), max(ka[0], kb[0])
	y0, y1 := min(ka[1], kb[1]), max(ka[1], kb[1])
	if (x1-x0+1)*(y1-y0+1) <= 16 {
		for x := x0; x <= x1; x++ {
			for y := y0; y <= y1; y++ {
				fn([2]int{x, y})
			}
		}
		return
	}
	// Half-cell steps emit the cells the segment CROSSES — nothing more.
	// That is sufficient for every consumer: Grid.Near scans a +1-cell
	// margin around the query, and lineIndex dilates its hood at build
	// time, so a corner-clipped cell the stepping skips is always covered
	// by a neighboring crossed cell inside those margins. (A 3×3 stamp
	// here once "helped" — and made the continental index 9× fatter for
	// zero extra correctness.)
	seen := map[[2]int]bool{}
	n := int(math.Ceil(a.Dist(b)/(cell/2))) + 1
	for i := 0; i <= n; i++ {
		t := float64(i) / float64(n)
		c := key(Pt{a.X + t*(b.X-a.X), a.Y + t*(b.Y-a.Y)})
		if !seen[c] {
			seen[c] = true
			fn(c)
		}
	}
}

// segWithin reports segDist(p,a,b) <= reach with the identical outcome but
// (almost) never the square root: the squared comparison decides outside a
// ±1e-9 relative band around reach², and the knife edge falls back to the
// exact compare. (fl(dx²+dy²) is within (1±3ε) of the true square and Hypot
// within 1 ulp of the true distance, so decisions outside the band agree.)
func segWithin(p, a, b Pt, reach float64) bool {
	d2, _, _ := segDist2(p, a, b)
	r2 := reach * reach
	if d2 <= r2*(1-1e-9) {
		return true
	}
	if d2 > r2*(1+1e-9) {
		return false
	}
	return segDist(p, a, b) <= reach
}

// segWithinStrict is segWithin for the strict comparison segDist < reach.
func segWithinStrict(p, a, b Pt, reach float64) bool {
	d2, _, _ := segDist2(p, a, b)
	r2 := reach * reach
	if d2 < r2*(1-1e-9) {
		return true
	}
	if d2 >= r2*(1+1e-9) {
		return false
	}
	return segDist(p, a, b) < reach
}

// Near visits every distinct line with at least one segment within reach of
// p, passing the line index. Visits are deduplicated.
// nearScratch is a generation-stamped seen-set reused across Near calls: a
// per-call map[int]bool was the single largest allocation site in the whole
// pipeline. Pooled because Grid is queried from ParFor goroutines.
type nearScratch struct {
	seen  []uint32
	epoch uint32
}

var nearPool = sync.Pool{New: func() any { return new(nearScratch) }}

func (g *Grid) Near(p Pt, reach float64, fn func(line int)) {
	// NOTE: the visit ORDER (cell scan order, first-witness per line) is
	// load-bearing — callers break score ties by first visit (e.g. FAIR's
	// trackCurveBetween). Changing the scan radius changes that order even
	// though the visited SET is identical; keep +1.
	sc := nearPool.Get().(*nearScratch)
	if len(sc.seen) < len(g.lines) {
		sc.seen = make([]uint32, len(g.lines))
		sc.epoch = 0
	}
	sc.epoch++
	if sc.epoch == 0 {
		clear(sc.seen)
		sc.epoch = 1
	}
	r := int(math.Ceil(reach/g.cell)) + 1
	k := g.key(p)
	for dx := -r; dx <= r; dx++ {
		for dy := -r; dy <= r; dy++ {
			for _, ref := range g.cellRefs(k[0]+dx, k[1]+dy) {
				if sc.seen[ref.line] == sc.epoch {
					continue
				}
				l := g.lines[ref.line]
				if segWithin(p, l.Pts[ref.seg-1], l.Pts[ref.seg], reach) {
					sc.seen[ref.line] = sc.epoch
					fn(ref.line)
				}
			}
		}
	}
	nearPool.Put(sc)
}

type projHit struct {
	line    int
	best2   float64
	bestSeg int
	bestT   float64
	bdx     float64
	bdy     float64
}

type nearProjScratch struct {
	seen  []uint32
	slot  []int32
	hits  []projHit
	epoch uint32
}

var nearProjPool = sync.Pool{New: func() any { return new(nearProjScratch) }}

// NearProject visits every distinct line passing filter with at least one
// segment within reach of p, passing the exact closest projection (arc, dist)
// among segments within reach. When a line's closest point is within reach,
// the result is bit-identical to Line.ProjectArc(p) without scanning segments
// outside the local grid cells.
func (g *Grid) NearProject(p Pt, reach float64, filter func(line int) bool, fn func(line int, arc, dist float64)) {
	sc := nearProjPool.Get().(*nearProjScratch)
	n := len(g.lines)
	if len(sc.seen) < n {
		sc.seen = make([]uint32, n)
		sc.slot = make([]int32, n)
		sc.epoch = 0
	}
	sc.epoch++
	if sc.epoch == 0 {
		clear(sc.seen)
		sc.epoch = 1
	}
	epoch := sc.epoch
	sc.hits = sc.hits[:0]
	r2 := reach * reach
	r2Hi := r2 * (1 + 1e-9)
	// Exact radius: |floor(q/cell) - floor(p/cell)| <= ceil(|q-p|/cell) for all reals.
	r := int(math.Ceil(reach / g.cell))
	k := g.key(p)
	for dx := -r; dx <= r; dx++ {
		for dy := -r; dy <= r; dy++ {
			for _, ref := range g.cellRefs(k[0]+dx, k[1]+dy) {
				li := ref.line
				if filter != nil && !filter(li) {
					continue
				}
				l := g.lines[li]
				a, b := l.Pts[ref.seg-1], l.Pts[ref.seg]
				ab := b.Sub(a)
				n2 := ab.Dot(ab)
				t := 0.0
				if n2 > 1e-18 {
					t = math.Max(0, math.Min(1, p.Sub(a).Dot(ab)/n2))
				}
				q := a.Add(ab.Scale(t))
				ddx, ddy := p.X-q.X, p.Y-q.Y
				d2 := ddx*ddx + ddy*ddy
				if d2 > r2Hi {
					continue
				}
				if sc.seen[li] != epoch {
					sc.seen[li] = epoch
					sc.slot[li] = int32(len(sc.hits))
					sc.hits = append(sc.hits, projHit{
						line: li, best2: d2, bestSeg: ref.seg, bestT: t, bdx: ddx, bdy: ddy,
					})
				} else {
					h := &sc.hits[sc.slot[li]]
					if d2 < h.best2 || (d2 == h.best2 && ref.seg < h.bestSeg) {
						h.best2 = d2
						h.bestSeg = ref.seg
						h.bestT = t
						h.bdx = ddx
						h.bdy = ddy
					}
				}
			}
		}
	}
	for i := range sc.hits {
		h := &sc.hits[i]
		d := math.Hypot(h.bdx, h.bdy)
		if d > reach {
			continue
		}
		l := g.lines[h.line]
		si := h.bestSeg
		a, b := l.Pts[si-1], l.Pts[si]
		q := a.Add(b.Sub(a).Scale(h.bestT))
		arc := l.arc[si-1] + a.Dist(q)
		fn(h.line, arc, d)
	}
	nearProjPool.Put(sc)
}

// NearestDist returns the distance from p to the nearest indexed segment
// within maxReach, or +Inf.
func (g *Grid) NearestDist(p Pt, maxReach float64) float64 {
	best2 := math.Inf(1)
	var bdx, bdy float64
	r := int(math.Ceil(maxReach/g.cell)) + 1
	k := g.key(p)
	for dx := -r; dx <= r; dx++ {
		for dy := -r; dy <= r; dy++ {
			for _, ref := range g.cellRefs(k[0]+dx, k[1]+dy) {
				l := g.lines[ref.line]
				d2, ddx, ddy := segDist2(p, l.Pts[ref.seg-1], l.Pts[ref.seg])
				if d2 < best2 {
					best2, bdx, bdy = d2, ddx, ddy
				}
			}
		}
	}
	if math.IsInf(best2, 1) {
		return best2
	}
	return math.Hypot(bdx, bdy)
}
