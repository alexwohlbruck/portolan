package pipeline

import (
	"math"
	"sort"
	"strings"

	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
	"github.com/alexwohlbruck/portolan/internal/mode"
)

// BuildBusStops lists every stop a bus pattern calls at, one entry per
// GTFS stop. Pass the feed's whole pattern list, not the drawn one:
// coverage pruning decides what is worth drawing, not which stops exist. Buses draw no stations, so without this their stops never
// reached OSM matching and kept the feed's bookkeeping names everywhere
// downstream ("BROADWAY/W 42 ST"). A bus stop is its own pole: the two
// directions of one corner are two stops with two OSM nodes, so nothing
// is grouped.
func BuildBusStops(feed *gtfs.Feed, pats []gtfs.Pattern, bbox []float64) []Station {
	in := func(sid string) (gtfs.Stop, bool) {
		st, ok := feed.Stops[sid]
		if !ok {
			return st, false
		}
		if len(bbox) == 4 {
			const margin = 0.02
			ll := st.LL
			if ll.Lon < bbox[0]-margin || ll.Lon > bbox[2]+margin ||
				ll.Lat < bbox[1]-margin || ll.Lat > bbox[3]+margin {
				return st, false
			}
		}
		return st, true
	}
	// a stop any other mode calls at belongs to its drawn station, which
	// names it; a second, bus-only verdict would fight that one
	station := map[string]bool{}
	for _, p := range pats {
		if c := mode.Of(p.Route.Type); c != mode.Bus && !c.Hidden() {
			for _, sid := range p.StopIDs {
				station[sid] = true
			}
		}
	}
	seen := map[string]bool{}
	var ids []string
	for _, p := range pats {
		if mode.Of(p.Route.Type) != mode.Bus {
			continue
		}
		for _, sid := range p.StopIDs {
			if !seen[sid] && !station[sid] {
				seen[sid] = true
				ids = append(ids, sid)
			}
		}
	}
	sort.Strings(ids)
	var out []Station
	for _, sid := range ids {
		st, ok := in(sid)
		if !ok || st.Name == "" {
			continue
		}
		out = append(out, Station{Name: st.Name, LL: st.LL,
			Modes: []string{mode.Bus.String()}, StopIDs: []string{sid}})
	}
	return out
}

// signNames collects the OSM name each renamed station's GTFS stops are to
// carry in the corrected export, keyed by stop id as loadFeeds prefixed it.
// Only a station that actually took an OSM name contributes: a match that
// kept the feed's own spelling leaves its stops alone.
func signNames(groups ...[]Station) map[string]string {
	out := map[string]string{}
	for _, sts := range groups {
		for _, s := range sts {
			if !s.Renamed {
				continue
			}
			for _, sid := range s.StopIDs {
				out[sid] = s.Name
			}
		}
	}
	return out
}

const (
	// curbMinM, curbMaxM: how far right of the bus's path a pole must
	// stand to be on this direction's kerb. Nearer is the centreline or
	// the far side; farther is another street.
	curbMinM, curbMaxM = 3.0, 25.0
	// poleMinM: a pole nearer than this is where the feed already has it.
	poleMinM = 1.0
	// poleAlongM: how far along the street a pole may move a stop on
	// identity alone. Past it the feed is the better guess unless a
	// neighbouring feed says otherwise: agencies move stops across an
	// intersection and the old pole stays mapped.
	poleAlongM = 25.0
	// peerSameM: how close two feeds' copies of a stop are when they agree.
	peerSameM = 15.0
	// peerAuditMin: how many of a feed's stops its neighbours must place
	// on the OSM pole, with none placed on the feed's own point, before
	// its coded poles are believed at any distance.
	peerAuditMin = 3
)

// polePositions places bus stops on their OSM poles, keyed by stop id as
// loadFeeds prefixed it.
//
// Which pole: one whose ref is the stop's code, though past osmSureM its
// name must agree too, or a neighbouring feed must file the code there. A pole carrying a different code is another stop,
// however alike the names. Otherwise a name match counts only where OSM
// maps at least as many poles of the name around that pole as the feed
// files stops: one pole for both directions of a corner cannot say which
// side either stop is on.
//
// Whether to move: the pole must stand on the right of the buses that
// call there, and within poleAlongM along the street. A coded pole
// farther along is taken when a neighbouring feed files the same code on
// it, or when neighbours have shown this feed misplaces its stops.
func polePositions(stops []Station, ostops []OSMStop, stopOf func(stopID string) gtfs.Stop,
	sides map[string]stopSide, frame geo.Frame, peers peerStops) map[string]geo.LL {

	ocorp := make([][]string, len(ostops))
	for i := range ostops {
		ocorp[i] = ostops[i].toks
	}
	fcorp := make([][]string, len(stops))
	for i, s := range stops {
		if len(s.StopIDs) == 1 {
			fcorp[i] = nameTokens(stopOf(s.StopIDs[0]).Name)
		}
	}
	idf, exp := idfOf(fcorp, ocorp), newExpansions(ocorp)
	agree := func(feed []string, o OSMStop) bool {
		ca, cb, swapped := nameCover(feed, o.toks, idf, exp.plausible)
		return !swapped && math.Min(ca, cb) >= busAgree
	}
	byID := map[string]OSMStop{}
	byRef := map[string][]OSMStop{}
	poles := map[string][]geo.LL{}
	for _, o := range ostops {
		byID[o.ID] = o
		if !o.Classes["bus"] {
			continue
		}
		if o.Ref != "" {
			byRef[o.Ref] = append(byRef[o.Ref], o)
		}
		k := strings.Join(o.toks, " ")
		poles[k] = append(poles[k], o.LL)
	}
	filed := map[string][]geo.LL{}
	for _, s := range stops {
		filed[s.Name] = append(filed[s.Name], s.LL)
	}
	near := func(pts []geo.LL, at geo.LL) int {
		n := 0
		for _, p := range pts {
			if metersBetween(p, at) <= busSiblingM {
				n++
			}
		}
		return n
	}

	type candidate struct {
		id, code string
		feed, at geo.LL
		far      bool // past poleAlongM: needs a second opinion
		coded    bool // the pole carries the stop's code
		named    bool // and its name
	}
	var cands []candidate
	for i, s := range stops {
		if len(s.StopIDs) != 1 {
			continue
		}
		c := candidate{id: s.StopIDs[0], feed: s.LL}
		c.code = stopOf(c.id).Code
		var pole OSMStop
		if p, d, ok := poleByRef(byRef[c.code], s.LL); ok {
			c.coded, c.named = true, agree(fcorp[i], p)
			if d > osmSureM && !c.named && !peers.near(c.code, p.LL, peerSameM) {
				continue
			}
			pole = p
		} else {
			p, ok := byID[s.OSMID]
			if !ok || (p.Ref != "" && c.code != "" && p.Ref != c.code) {
				continue
			}
			if near(filed[s.Name], p.LL) > near(poles[strings.Join(p.toks, " ")], p.LL) {
				continue
			}
			pole = p
		}
		side, ok := sides[c.id]
		if !ok {
			continue
		}
		along, right := side.offset(frame.ToXY(pole.LL))
		if right <= curbMinM || right > curbMaxM {
			continue
		}
		c.at, c.far = pole.LL, math.Abs(along) >= poleAlongM
		cands = append(cands, c)
	}

	forPole, forFeed := 0, 0
	for _, c := range cands {
		if !c.far || !c.coded {
			continue
		}
		if peers.near(c.code, c.at, peerSameM) {
			forPole++
		} else if peers.near(c.code, c.feed, peerSameM) {
			forFeed++
		}
	}
	misplaces := forPole >= peerAuditMin && forFeed == 0

	out := map[string]geo.LL{}
	for _, c := range cands {
		if c.far && !(c.coded && (peers.near(c.code, c.at, peerSameM) || (misplaces && c.named))) {
			continue
		}
		if metersBetween(c.feed, c.at) >= poleMinM {
			out[c.id] = c.at
		}
	}
	return out
}

// poleByRef is the nearest pole carrying the stop's code within match
// range. Codes are only unique per operator, so a far one is another
// network's.
func poleByRef(cands []OSMStop, at geo.LL) (OSMStop, float64, bool) {
	var best OSMStop
	bestD, found := osmMatchRadiusM, false
	for _, o := range cands {
		if d := metersBetween(o.LL, at); d <= bestD {
			best, bestD, found = o, d, true
		}
	}
	return best, bestD, found
}

// stopFix is what the corrected export changes in one stops.txt row.
type stopFix struct {
	Name  string // "" keeps the feed's
	LL    geo.LL
	Moved bool
}

func stopFixes(names map[string]string, poles map[string]geo.LL) map[string]stopFix {
	out := map[string]stopFix{}
	for id, n := range names {
		out[id] = stopFix{Name: n}
	}
	for id, ll := range poles {
		f := out[id]
		f.LL, f.Moved = ll, true
		out[id] = f
	}
	return out
}

// busSiblingM: how far apart two same-named bus stops may be and still be
// the two directions of one stop.
const busSiblingM = 150.0

// withSiblings extends bus stop matches to their unmatched other half. A
// feed files a stop once per direction under one name, OSM often maps
// only one of the two poles, and a rename must move every stop of a name
// together — so one matched direction held both at the feed's name. The
// sibling takes the same OSM name, which its own name already agrees
// with, but not the OSM id: that node is the pole across the street.
func withSiblings(stops []Station, ms []StopMatch) []StopMatch {
	matched := make([]bool, len(stops))
	for _, m := range ms {
		matched[m.Station] = true
	}
	byName := map[string][]StopMatch{}
	for _, m := range ms {
		byName[stops[m.Station].Name] = append(byName[stops[m.Station].Name], m)
	}
	out := append([]StopMatch(nil), ms...)
	for i, s := range stops {
		if matched[i] {
			continue
		}
		for _, m := range byName[s.Name] {
			if metersBetween(s.LL, stops[m.Station].LL) <= busSiblingM {
				out = append(out, StopMatch{Station: i, FeedName: s.Name,
					OSMName: m.OSMName, Sim: m.Sim, LostInfo: m.LostInfo})
				break
			}
		}
	}
	return out
}
