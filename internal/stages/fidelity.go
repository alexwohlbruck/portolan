package stages

import (
	"fmt"
	"sort"

	"github.com/alexwohlbruck/portolan/internal/geo"
)

// OffShape is how far a matched walk may sit from its pattern's own shape
// before that stretch counts against the match. Wide enough for the next
// track over, a station throat and a shape drawn down the middle of a
// four-track corridor; a wrong branch, a ghost loop or a hook is several
// times that.
const OffShape = 25.0

// Fidelity is MATCH scored against the only ground truth every feed
// carries: its own shapes. Off is the arc, in metres, that matched walks
// ride more than OffShape from the shape they were matched from; Total is
// all the arc scored. Patterns matched on a sibling's path (Path.Guide)
// are left out — their shape was already judged a lie.
//
// It is a gate only where the feed's shapes are traced on the track
// (London's sit within a metre of OSM); where they are schematic chords
// (New York) the number measures the feed, not the match, so the bar is a
// per-feed choice and the default is none.
type Fidelity struct {
	Off, Total float64
	// Bridged: arc that rides no track at all, only the shape's own
	// chord across a gap. It is never off its shape, so a match that
	// gives up steel for chords would otherwise score better for it.
	Bridged float64
	Worst   []string // the heaviest offenders, "route/shape: N m"
}

func (f Fidelity) Pct() float64 {
	if f.Total == 0 {
		return 0
	}
	return 100 * f.Off / f.Total
}

func ShapeFidelity(paths []Path, frame geo.Frame) Fidelity {
	const ds = 10.0
	type bad struct {
		id  string
		off float64
	}
	type patRes struct {
		off, total, bridged float64
		id                  string
	}
	results := make([]patRes, len(paths))
	geo.ParForAll(0, len(paths), func(pi int) {
		pa := paths[pi]
		if pa.Guide != "" || pa.Line == nil || len(pa.Pattern.Shape) < 2 {
			return
		}
		pts := make([]geo.Pt, len(pa.Pattern.Shape))
		for i, ll := range pa.Pattern.Shape {
			pts[i] = frame.ToXY(ll)
		}
		shape := geo.NewLine(pts)
		shapeLen := shape.Len()
		lineLen := pa.Line.Len()
		off := 0.0
		total := 0.0
		for arc := 0.0; arc <= lineLen; arc += ds {
			// a walk is whole pieces, so it runs on past both terminals
			// to the next junction; the terminal cut trims that later.
			// Arc whose nearest shape point is the shape's own end is
			// that overrun, not a statement about the match.
			pt := pa.Line.AtArc(arc)
			sa, d, ok := shape.ProjectArcCapped(pt, OffShape)
			if !ok {
				sa, d = shape.ProjectArc(pt)
			}
			if sa <= 1 || sa >= shapeLen-1 {
				continue
			}
			total += ds
			if d > OffShape {
				off += ds
			}
		}
		// a boat on open water is not a bridge over missing track: OSM
		// maps few ferry lanes and a ferry rides its own shape between
		// them by design, so only the rail and street layers count
		bridged := 0.0
		for _, st := range pa.Steps {
			if st.Piece == -1 && st.Gap != nil && !st.OnTrack && patternLayer(pa.Pattern.Route.Type) != "seaway" {
				bridged += st.Gap.Len()
			}
		}
		results[pi] = patRes{
			off:     off,
			total:   total,
			bridged: bridged,
			id:      pa.Pattern.Route.ID + "/" + pa.Pattern.ShapeID,
		}
	})
	var f Fidelity
	var worst []bad
	for _, r := range results {
		f.Off += r.off
		f.Total += r.total
		f.Bridged += r.bridged
		if r.off > 0 {
			worst = append(worst, bad{r.id, r.off})
		}
	}
	sort.Slice(worst, func(a, b int) bool {
		if worst[a].off != worst[b].off {
			return worst[a].off > worst[b].off
		}
		return worst[a].id < worst[b].id
	})
	for i := 0; i < len(worst) && i < 5; i++ {
		f.Worst = append(f.Worst, fmt.Sprintf("%s: %.0f m", worst[i].id, worst[i].off))
	}
	return f
}
