package pipeline

import (
	"math"
	"sort"

	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
	"github.com/alexwohlbruck/portolan/internal/mode"
)

const (
	// sideReachM: how far a stop may sit from a shape and still be judged
	// against it. Wider than any street, narrower than a block.
	sideReachM = 40.0
	// sideTangentM: half the window a shape's direction is read over.
	sideTangentM = 15.0
	// sideReturnM: how far past a stop a shape is watched for doubling
	// back along the same street, which leaves the direction unsaid.
	sideReturnM = 1500.0
)

// stopSide is how a bus stop sits against the buses that call at it.
type stopSide struct {
	At    geo.Pt  // foot of the stop on the bus's path
	Dir   geo.Pt  // unit direction of travel there
	Right float64 // metres right of travel; negative is across the street
}

// offset is where p sits against the path: metres along travel from the
// stop's foot, and metres right of it.
func (s stopSide) offset(p geo.Pt) (along, right float64) {
	v := p.Sub(s.At)
	return s.Dir.Dot(v), -s.Dir.Cross(v)
}

// stopSides reads each stop's side of the street off the shapes of the
// patterns of one class that call there. A stop gets no verdict when it has no shape
// within reach, when its patterns pass in different directions, or when
// one shape doubles back past it. bothWays keeps those last two: the side
// then means nothing, but the path the stop is on still does.
func stopSides(pats []gtfs.Pattern, class mode.Class, bothWays bool, stops map[string]gtfs.Stop, frame geo.Frame) map[string]stopSide {
	seen := map[string][]stopSide{}
	bad := map[string]bool{}
	for _, p := range pats {
		if mode.Of(p.Route.Type) != class || len(p.Shape) < 2 {
			continue
		}
		pts := make([]geo.Pt, len(p.Shape))
		for i, ll := range p.Shape {
			pts[i] = frame.ToXY(ll)
		}
		line := geo.NewLine(pts)
		arc := line.ArcTable()
		from := 0
		for _, id := range p.StopSeq {
			st, ok := stops[id]
			if !ok {
				continue
			}
			q := frame.ToXY(st.LL)
			seg, foot, ok := firstPass(pts, q, from)
			if !ok {
				continue
			}
			from = seg
			s := arc[seg] + pts[seg].Dist(foot)
			dir := line.TangentAtArc(s, sideTangentM)
			if !bothWays && doublesBack(pts, arc, q, seg, dir) {
				bad[id] = true
				continue
			}
			side := stopSide{At: foot, Dir: dir}
			_, side.Right = side.offset(q)
			seen[id] = append(seen[id], side)
		}
	}
	out := map[string]stopSide{}
	for id, ss := range seen {
		if bad[id] || !sameWay(ss, bothWays) {
			continue
		}
		sort.Slice(ss, func(i, j int) bool { return ss[i].Right < ss[j].Right })
		out[id] = ss[len(ss)/2]
	}
	return out
}

// firstPass finds where the path first comes within reach of q at or
// after segment from, and the closest point of that pass.
func firstPass(pts []geo.Pt, q geo.Pt, from int) (seg int, foot geo.Pt, ok bool) {
	best := math.Inf(1)
	for i := from; i+1 < len(pts); i++ {
		f := footOn(q, pts[i], pts[i+1])
		d := q.Dist(f)
		if d > sideReachM {
			if ok {
				break
			}
			continue
		}
		if d < best {
			best, seg, foot, ok = d, i, f, true
		}
	}
	return seg, foot, ok
}

// doublesBack reports whether the path returns past q the other way
// shortly after the pass at seg.
func doublesBack(pts []geo.Pt, arc []float64, q geo.Pt, seg int, dir geo.Pt) bool {
	left := false
	for i := seg + 1; i+1 < len(pts) && arc[i]-arc[seg] <= sideReturnM; i++ {
		near := q.Dist(footOn(q, pts[i], pts[i+1])) <= sideReachM
		if !near {
			left = true
			continue
		}
		if left && pts[i+1].Sub(pts[i]).Unit().Dot(dir) < 0 {
			return true
		}
	}
	return false
}

func sameWay(ss []stopSide, orBack bool) bool {
	for _, s := range ss[1:] {
		along := s.Dir.Dot(ss[0].Dir)
		if orBack {
			along = math.Abs(along)
		}
		if along < 0.5 {
			return false
		}
	}
	return true
}

func footOn(p, a, b geo.Pt) geo.Pt {
	ab := b.Sub(a)
	n2 := ab.Dot(ab)
	if n2 < 1e-18 {
		return a
	}
	return a.Add(ab.Scale(math.Max(0, math.Min(1, p.Sub(a).Dot(ab)/n2))))
}
