package pipeline

import (
	"encoding/json"
	"math"
	"os"
	"sort"

	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
)

const (
	// platOnM: a stop this close to a platform's footprint is on it.
	platOnM = 10.0
	// platReachM: how far off its platform a feed may file a stop.
	platReachM = 45.0
	// platInM: how far inside the platform's end a moved stop is put.
	platInM = 10.0
	// platTrackM: how far from a tram's path a platform may lie and still
	// be one it calls at: the far side of a double track, not the next
	// street's.
	platTrackM = 15.0
)

// OSMPlatform is a mapped rail platform's outline.
type OSMPlatform struct {
	ID   string
	Ring []geo.LL
	// Other: a bus bay or a subway platform. A tram stop standing on one
	// is on a platform, but none is moved to one.
	Other bool
}

// LoadOSMPlatforms reads the platform outlines of a stops extract: the
// features carrying a footprint. Extracts fetched before platforms were
// part of it have none, and nothing moves.
func LoadOSMPlatforms(path string) ([]OSMPlatform, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var fc struct {
		Features []struct {
			ID    string `json:"id"`
			Props struct {
				Footprint [][2]float64 `json:"footprint"`
				Other     bool         `json:"other_mode"`
			} `json:"properties"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, err
	}
	var out []OSMPlatform
	for _, f := range fc.Features {
		if len(f.Props.Footprint) < 2 {
			continue
		}
		p := OSMPlatform{ID: f.ID, Other: f.Props.Other}
		for _, c := range f.Props.Footprint {
			p.Ring = append(p.Ring, geo.LL{Lon: c[0], Lat: c[1]})
		}
		out = append(out, p)
	}
	return out, nil
}

// platformPositions moves tram stops the feed files off their platform
// onto it, just inside its nearest end, keyed by stop id as loadFeeds
// prefixed it. A platform is a
// structure traced from imagery, so a stop 40 m from the nearest one is
// misfiled, where a bus stop 40 m from a pole may only be newer than the
// pole. The platform must lie along the stop's own track, and be the only
// one in reach or much the nearest: two side platforms the same distance
// off do not say which direction is whose.
func platformPositions(stops map[string]gtfs.Stop, plats []OSMPlatform,
	sides map[string]stopSide, frame geo.Frame) map[string]geo.LL {

	type outline struct {
		pts    []geo.Pt
		closed bool
		mid    geo.Pt
		other  bool
	}
	outlines := make([]outline, len(plats))
	for i, p := range plats {
		o := outline{pts: make([]geo.Pt, len(p.Ring)), other: p.Other}
		for j, ll := range p.Ring {
			o.pts[j] = frame.ToXY(ll)
		}
		n := len(o.pts)
		o.closed = n > 3 && o.pts[0] == o.pts[n-1]
		sum := o.pts
		if o.closed {
			sum = o.pts[:n-1]
		}
		for _, q := range sum {
			o.mid = o.mid.Add(q)
		}
		o.mid = o.mid.Scale(1 / float64(len(sum)))
		outlines[i] = o
	}
	nearest := func(o outline, q geo.Pt) (geo.Pt, float64) {
		if o.closed && inRing(q, o.pts) {
			return q, 0
		}
		at, best := q, math.Inf(1)
		for i := 0; i+1 < len(o.pts); i++ {
			if f := footOn(q, o.pts[i], o.pts[i+1]); q.Dist(f) < best {
				at, best = f, q.Dist(f)
			}
		}
		return at, best
	}

	out := map[string]geo.LL{}
	for id, side := range sides {
		q := frame.ToXY(stops[id].LL)
		type cand struct {
			d       float64
			at, mid geo.Pt
		}
		var cands []cand
		on := false
		for _, o := range outlines {
			if math.Abs(o.mid.X-q.X) > 500 || math.Abs(o.mid.Y-q.Y) > 500 {
				continue
			}
			at, d := nearest(o, q)
			if d <= platOnM {
				on = true
				break
			}
			if _, right := side.offset(o.mid); !o.other && d <= platReachM && math.Abs(right) <= platTrackM {
				cands = append(cands, cand{d, at, o.mid})
			}
		}
		if on || len(cands) == 0 {
			continue
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].d < cands[j].d })
		if len(cands) > 1 && cands[1].d < 2*cands[0].d {
			continue
		}
		c := cands[0]
		in := c.mid.Sub(c.at)
		if in.Norm() > platInM {
			in = in.Unit().Scale(platInM)
		}
		out[id] = frame.ToLL(c.at.Add(in))
	}
	return out
}

func inRing(p geo.Pt, ring []geo.Pt) bool {
	in := false
	for i, j := 0, len(ring)-1; i < len(ring); j, i = i, i+1 {
		a, b := ring[i], ring[j]
		if (a.Y > p.Y) != (b.Y > p.Y) && p.X < (b.X-a.X)*(p.Y-a.Y)/(b.Y-a.Y)+a.X {
			in = !in
		}
	}
	return in
}
