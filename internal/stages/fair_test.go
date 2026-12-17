package stages

import (
	"math"
	"testing"

	"github.com/alexwohlbruck/portolan/internal/geo"
)

func TestInfillCurves(t *testing.T) {
	t.Run("straight run untouched", func(t *testing.T) {
		pts := []geo.Pt{{X: 0, Y: 0}, {X: 50, Y: 0}, {X: 120, Y: 0}, {X: 200, Y: 0}}
		got := infillCurves(pts, 1.0)
		if len(got) != len(pts) {
			t.Fatalf("straight line subdivided: got %d pts, want %d", len(got), len(pts))
		}
		for i := range pts {
			if got[i] != pts[i] {
				t.Fatalf("pt[%d] moved: %v -> %v", i, pts[i], got[i])
			}
		}
	})

	t.Run("sparse curve subdivided with pinned ends and bounded deviation", func(t *testing.T) {
		// 90-degree circular arc of radius 100 m sampled sparsely (every 22.5° = ~39 m chord)
		const R = 100.0
		var pts []geo.Pt
		for k := 0; k <= 4; k++ {
			a := float64(k) * (math.Pi / 8)
			pts = append(pts, geo.Pt{X: R * math.Cos(a), Y: R * math.Sin(a)})
		}
		got := infillCurves(pts, 1.0)
		if len(got) <= len(pts) {
			t.Fatalf("expected sparse curve to be subdivided, got %d pts (in %d)", len(got), len(pts))
		}
		if got[0] != pts[0] || got[len(got)-1] != pts[len(pts)-1] {
			t.Fatalf("endpoints moved: (%v,%v) -> (%v,%v)", pts[0], pts[len(pts)-1], got[0], got[len(got)-1])
		}
		// Max per-vertex turn angle should drop sharply vs the 22.5° input facets.
		inTurn := geo.MaxTurnDeg(pts)
		outTurn := geo.MaxTurnDeg(got)
		if outTurn >= inTurn/2 {
			t.Fatalf("expected smoother turns: in=%.1f° out=%.1f°", inTurn, outTurn)
		}
		// Every infilled point should beat the original chord's 1.92 m sagitta
		// (and stay well within 1.2 m of the true R=100 m circle, even on end spans).
		for i, p := range got {
			errR := math.Abs(p.Norm() - R)
			if errR > 1.2 {
				t.Fatalf("pt[%d] drifted %.2f m from true arc", i, errR)
			}
		}
	})

	t.Run("sharp reversal not overshot", func(t *testing.T) {
		pts := []geo.Pt{{X: 0, Y: 0}, {X: 50, Y: 0}, {X: 20, Y: 10}}
		got := infillCurves(pts, 1.0)
		if len(got) != len(pts) {
			t.Fatalf("sharp reversal (>65°) should not be splined: got %d pts, want %d", len(got), len(pts))
		}
	})
}
