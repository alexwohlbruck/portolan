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
	var f Fidelity
	var worst []bad
	for _, pa := range paths {
		if pa.Guide != "" || pa.Line == nil || len(pa.Pattern.Shape) < 2 {
			continue
		}
		pts := make([]geo.Pt, len(pa.Pattern.Shape))
		for i, ll := range pa.Pattern.Shape {
			pts[i] = frame.ToXY(ll)
		}
		shape := geo.NewLine(pts)
		off := 0.0
		total := 0.0
		for arc := 0.0; arc <= pa.Line.Len(); arc += ds {
			// a walk is whole pieces, so it runs on past both terminals
			// to the next junction; the terminal cut trims that later.
			// Arc whose nearest shape point is the shape's own end is
			// that overrun, not a statement about the match.
			sa, d := shape.ProjectArc(pa.Line.AtArc(arc))
			if sa <= 1 || sa >= shape.Len()-1 {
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
		for _, st := range pa.Steps {
			if st.Piece == -1 && st.Gap != nil && !st.OnTrack && patternLayer(pa.Pattern.Route.Type) != "seaway" {
				f.Bridged += st.Gap.Len()
			}
		}
		f.Off += off
		f.Total += total
		if off > 0 {
			worst = append(worst, bad{pa.Pattern.Route.ID + "/" + pa.Pattern.ShapeID, off})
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
