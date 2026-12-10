package pipeline

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
	"github.com/alexwohlbruck/portolan/internal/mode"
)

func TestNumbersAbbreviateOnlyTheirOwnOrdinal(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"4", "4th", true},
		{"42", "42nd", true},
		{"4", "42nd", false},
		{"8", "81st", false},
		{"81", "8", false},
	}
	for _, c := range cases {
		if got := abbreviates(c.a, c.b); got != c.want {
			t.Errorf("abbreviates(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestContractionsAbbreviateButTyposDoNot(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"blvd", "boulevard", true},
		{"pkwy", "parkway", true},
		{"rd", "road", true},
		{"tpke", "turnpike", true},
		{"rockway", "rockaway", false},   // OSM typo, one letter apart
		{"sedgewick", "sedgwick", false}, // the other way round
		{"blvd", "road", false},
		{"jr", "junior", true},
		{"sq", "square", true},
		{"rer", "routiere", false}, // the Paris RER, not a contraction
	}
	for _, c := range cases {
		if got := abbreviates(c.a, c.b); got != c.want {
			t.Errorf("abbreviates(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func idfFlat(names ...string) map[string]float64 {
	var corp [][]string
	for _, n := range names {
		corp = append(corp, nameTokens(n))
	}
	return idfOf(corp)
}

func TestNameCoverSeesASwappedStreet(t *testing.T) {
	idf := idfFlat("147 AV /GUY R BREWER BLVD", "147th Street & Guy R Brewer Boulevard",
		"Rockaway Tpke", "Rockaway Boulevard", "Astoria Blvd", "Astoria Boulevard South",
		"E 34TH AVE & PARK AVE", "East 34th Street & Park Avenue")
	any := func(string, string) bool { return true }
	if _, _, swapped := nameCover(nameTokens("147 AV /GUY R BREWER BLVD"),
		nameTokens("147th Street & Guy R Brewer Boulevard"), idf, any); !swapped {
		t.Error("147 Av is not 147th Street")
	}
	if _, _, swapped := nameCover(nameTokens("ASTORIA BLVD"),
		nameTokens("Astoria Boulevard South"), idf, any); swapped {
		t.Error("OSM adding South is detail, not a different street")
	}
	if _, _, swapped := nameCover(nameTokens("E 34TH AVE & PARK AVE"),
		nameTokens("East 34th Street & Park Avenue"), idf, any); !swapped {
		t.Error("a repeated word hid the street OSM names differently")
	}
}

// Every corner has several poles metres apart, named for different
// streets or blocks: proximity cannot match a bus stop.
func TestBusStopNeedsItsOwnNameNotTheNearestPole(t *testing.T) {
	sts := []Station{testStation("5 AV/E 81 ST", 40.7779, -73.9637, "bus")}
	stops := []OSMStop{
		osmTestStop("node/1", "5th Avenue & 80th Street", 40.7776, -73.9640, false, "bus"),
		osmTestStop("node/2", "5th Avenue & East 82nd Street", 40.7787, -73.9632, false, "bus"),
	}
	if ms := MatchOSMStops(sts, stops, testFrame()); len(ms) != 0 {
		t.Errorf("matched %s to %q", ms[0].OSM, ms[0].OSMName)
	}
	stops = append(stops, osmTestStop("node/3", "5th Avenue & East 81st Street", 40.7781, -73.9636, false, "bus"))
	if ms := MatchOSMStops(sts, stops, testFrame()); len(ms) != 1 || ms[0].OSM != "node/3" {
		t.Errorf("want the 81st St pole, got %+v", ms)
	}
}

// The feed files both directions of a corner under one name; OSM mapped
// one pole. Both directions take its name, only one its id.
func TestBothDirectionsOfAStopRenameTogether(t *testing.T) {
	sts := []Station{
		testStation("QUEENS BLVD/52 ST", 40.742253, -73.912725, "bus"),
		testStation("QUEENS BLVD/52 ST", 40.742761, -73.912941, "bus"),
	}
	stops := []OSMStop{osmTestStop("node/9", "Queens Boulevard & 52nd Street", 40.742290, -73.912700, false, "bus")}
	ms := withSiblings(sts, MatchOSMStops(sts, stops, testFrame()))
	ApplyOSMStopMatches(sts, ms, true)
	for i, s := range sts {
		if s.Name != "Queens Boulevard & 52nd Street" || !s.Renamed {
			t.Errorf("direction %d kept %q", i, s.Name)
		}
	}
	ids := 0
	for _, s := range sts {
		if s.OSMID != "" {
			ids++
		}
	}
	if ids != 1 {
		t.Errorf("%d directions carry the one pole's id", ids)
	}
}

func TestStopClassesReadBusAndFerryTags(t *testing.T) {
	cases := []struct {
		props map[string]any
		want  string
	}{
		{map[string]any{"highway": "bus_stop"}, "bus"},
		{map[string]any{"public_transport": "platform", "bus": "yes"}, "bus"},
		{map[string]any{"public_transport": "stop_position", "ferry": "yes"}, "ferry"},
		{map[string]any{"public_transport": "station", "ferry": "yes"}, "ferry"},
		{map[string]any{"public_transport": "stop_position", "railway": "stop"}, "regional"},
	}
	for _, c := range cases {
		if got := osmStopClasses(c.props); !got[c.want] {
			t.Errorf("%v: classes %v, want %s", c.props, got, c.want)
		}
	}
	if got := osmStopClasses(map[string]any{"public_transport": "stop_position"}); len(got) != 0 {
		t.Errorf("an untagged stop position guessed %v", got)
	}
}

func TestFixStopRowsRewritesOnlyMatchedStops(t *testing.T) {
	in := "\xef\xbb\xbfstop_id,stop_name,stop_lat,stop_lon\n1,BROADWAY/W 42 ST,40.75,-73.98\n2,\"Kept, as is\",40.76,-73.97\n3,Folsom & Goss,40.017121,-105.263244\n"
	var out bytes.Buffer
	n, err := fixStopRows(strings.NewReader(in), &out, func(id string) stopFix {
		switch id {
		case "1":
			return stopFix{Name: "Broadway & West 42nd Street"}
		case "3":
			return stopFix{LL: geo.LL{Lat: 40.0165176, Lon: -105.2632043}, Moved: true}
		}
		return stopFix{}
	})
	if err != nil || n != 2 {
		t.Fatalf("changed %d, err %v", n, err)
	}
	want := "stop_id,stop_name,stop_lat,stop_lon\n1,Broadway & West 42nd Street,40.75,-73.98\n2,\"Kept, as is\",40.76,-73.97\n3,Folsom & Goss,40.0165176,-105.2632043\n"
	if out.String() != want {
		t.Errorf("got\n%s", out.String())
	}
}

var kerbFrame = geo.NewFrame(geo.LL{Lat: 40, Lon: -105.26})

// kerb places test stops and poles in metres against a bus path running
// north up x = 0, so x > 0 is the right-hand kerb.
func kerbStop(id, name, code string, x, y float64) (Station, gtfs.Stop) {
	ll := kerbFrame.ToLL(geo.Pt{X: x, Y: y})
	s := testStation(name, ll.Lat, ll.Lon, "bus")
	s.StopIDs = []string{id}
	return s, gtfs.Stop{Name: name, Code: code, LL: ll}
}

func kerbPole(id, name, ref string, x, y float64) OSMStop {
	ll := kerbFrame.ToLL(geo.Pt{X: x, Y: y})
	o := osmTestStop(id, name, ll.Lat, ll.Lon, false, "bus")
	o.Ref = ref
	return o
}

// kerbTown is a feed on that street, with enough other corners that
// "and" and "Street" weigh what they do in a real city.
type kerbTown struct {
	sts   []Station
	feed  map[string]gtfs.Stop
	poles []OSMStop
}

func newKerbTown() *kerbTown {
	t := &kerbTown{feed: map[string]gtfs.Stop{}}
	for i, n := range []string{"Pearl", "Walnut", "Spruce", "Pine", "Mapleton"} {
		y := 5000 + float64(i)*1000
		t.stop(n, n+" Street and 28th Street", "", 7, y)
		t.poles = append(t.poles, kerbPole("node/"+n, n+" St & 28th St", "", 7, y))
	}
	return t
}

func (t *kerbTown) stop(id, name, code string, x, y float64) {
	s, f := kerbStop(id, name, code, x, y)
	t.sts, t.feed[id] = append(t.sts, s), f
}

func (t *kerbTown) placed(peers peerStops) map[string]geo.LL {
	ApplyOSMStopMatches(t.sts, withSiblings(t.sts, MatchOSMStops(t.sts, t.poles, kerbFrame)), true)
	sides := map[string]stopSide{}
	for _, s := range t.sts {
		p := kerbFrame.ToXY(s.LL)
		sides[s.StopIDs[0]] = stopSide{At: geo.Pt{Y: p.Y}, Dir: geo.Pt{Y: 1}, Right: p.X}
	}
	out := polePositions(t.sts, t.poles, func(id string) gtfs.Stop { return t.feed[id] }, sides, kerbFrame, peers)
	for _, filler := range t.sts[:5] {
		delete(out, filler.StopIDs[0])
	}
	return out
}

func TestStopMovesOntoItsPoleOnItsOwnKerb(t *testing.T) {
	town := newKerbTown()
	town.stop("a", "Folsom Street and Goss Street", "", 8, 0)
	pole := kerbPole("node/1", "Folsom St & Goss St", "", 5, 12)
	town.poles = append(town.poles, pole)
	if got := town.placed(nil)["a"]; got != pole.LL {
		t.Errorf("placed at %v, want the pole at %v", got, pole.LL)
	}
}

// The pole a name finds is as often the other direction's.
func TestPoleAcrossTheStreetIsNotTheStop(t *testing.T) {
	for _, x := range []float64{-7, 0} {
		town := newKerbTown()
		town.stop("a", "Folsom Street and Goss Street", "", 8, 0)
		town.poles = append(town.poles, kerbPole("node/1", "Folsom St & Goss St", "", x, 12))
		if p := town.placed(nil); len(p) != 0 {
			t.Errorf("pole %.0f m right of travel moved the stop: %v", x, p)
		}
	}
}

// Boulder's HOP feed files Folsom & Goss 67 m up the block from its pole,
// and RTD moved stops across intersections that OSM still maps on the
// old side. Geometry cannot tell the two apart; a neighbour's feed can.
func TestFarPoleNeedsASecondOpinion(t *testing.T) {
	build := func() (*kerbTown, OSMStop) {
		town := newKerbTown()
		town.stop("161608", "Folsom Street and Goss Street", "33076", 8, 67)
		pole := kerbPole("node/4719873867", "Folsom St & Goss St", "33076", 5, 0)
		town.poles = append(town.poles, pole)
		return town, pole
	}
	town, pole := build()
	if p := town.placed(nil); len(p) != 0 {
		t.Errorf("moved 67 m on the pole's word alone: %v", p)
	}
	town, pole = build()
	if got := town.placed(peerStops{"33076": {pole.LL}})["161608"]; got != pole.LL {
		t.Errorf("placed at %v, want the pole a neighbour also files it at", got)
	}
}

// Enough stops a neighbour places on the pole, and none it places where
// the feed does, and the feed's other far poles are believed too.
func TestNeighboursShowAFeedMisplacesItsStops(t *testing.T) {
	build := func() (*kerbTown, peerStops) {
		town, peers := newKerbTown(), peerStops{}
		for i, n := range []string{"Arapahoe", "Canyon", "Iris"} {
			y := float64(i+1) * 1000
			code := "10" + n
			town.stop(n, "Folsom Street and "+n+" Avenue", code, 8, y+60)
			pole := kerbPole("node/"+n, "Folsom St & "+n+" Ave", code, 5, y)
			town.poles = append(town.poles, pole)
			peers[code] = []geo.LL{pole.LL}
		}
		town.stop("161608", "Folsom Street and Goss Street", "33076", 8, 67)
		town.poles = append(town.poles, kerbPole("node/4719873867", "Folsom St & Goss St", "33076", 5, 0))
		return town, peers
	}
	town, peers := build()
	if p := town.placed(peers); len(p) != 4 {
		t.Errorf("placed %d stops, want the three confirmed and Goss", len(p))
	}
	town, peers = build()
	town.stop("x", "Folsom Street and Grove Street", "999", 8, 9060)
	town.poles = append(town.poles, kerbPole("node/x", "Folsom St & Grove St", "999", 5, 9000))
	peers["999"] = []geo.LL{town.feed["x"].LL}
	if p := town.placed(peers); len(p) != 3 {
		t.Errorf("placed %d stops, want only the three a neighbour confirms", len(p))
	}
}

// Both directions of a corner, one mapped pole: either stop could be the
// one across the street, so neither moves.
func TestOnePoleCannotPlaceTwoDirections(t *testing.T) {
	town := newKerbTown()
	town.stop("a", "Folsom Street and Goss Street", "", 8, 0)
	town.stop("b", "Folsom Street and Goss Street", "", 8, 50)
	town.poles = append(town.poles, kerbPole("node/9", "Folsom St & Goss St", "", 5, 4))
	if p := town.placed(nil); len(p) != 0 {
		t.Errorf("moved %v", p)
	}
}

// The pole's code says which stop it is, past any name: Via's Folsom &
// Colorado name-matched RTD's 13044 pole a block away.
func TestPoleRefDecidesWhichStopItIs(t *testing.T) {
	other := kerbPole("node/13044", "Folsom & Colorado", "13044", 6, 20)
	own := kerbPole("node/33139", "Colorado Ave & Folsom St", "33139", 5, -15)
	for _, c := range []struct {
		poles []OSMStop
		want  int
	}{{[]OSMStop{other, own}, 1}, {[]OSMStop{other}, 0}} {
		town := newKerbTown()
		town.stop("161593", "Folsom & Colorado", "33139", 8, 0)
		town.poles = append(town.poles, c.poles...)
		p := town.placed(nil)
		if len(p) != c.want || (c.want == 1 && p["161593"] != own.LL) {
			t.Errorf("with %d poles placed %v, want its own pole or nothing", len(c.poles), p)
		}
	}
}

// RTD moved 20522 to 21st St; OSM's pole kept the code at 20th St.
func TestStalePoleKeepsItsCodeButNotTheStop(t *testing.T) {
	town := newKerbTown()
	town.stop("20522", "Larimer St & 21st St", "20522", 8, 150)
	town.poles = append(town.poles, kerbPole("node/7524723379", "Larimer Street & 20th Street", "20522", 5, 0))
	if p := town.placed(nil); len(p) != 0 {
		t.Errorf("moved to the old corner: %v", p)
	}
}

func busPattern(shape ...geo.Pt) gtfs.Pattern {
	p := gtfs.Pattern{Route: gtfs.Route{Type: 3}, StopSeq: []string{"s"}}
	for _, pt := range shape {
		p.Shape = append(p.Shape, kerbFrame.ToLL(pt))
	}
	return p
}

func TestStopSideIsReadOffTheShape(t *testing.T) {
	stops := map[string]gtfs.Stop{"s": {LL: kerbFrame.ToLL(geo.Pt{X: 7, Y: 100})}}
	north := busPattern(geo.Pt{Y: 0}, geo.Pt{Y: 300})
	south := busPattern(geo.Pt{Y: 300}, geo.Pt{Y: 0})
	if got := stopSides([]gtfs.Pattern{north}, mode.Bus, false, stops, kerbFrame)["s"].Right; math.Abs(got-7) > 0.1 {
		t.Errorf("northbound: %.1f m right, want 7", got)
	}
	if got := stopSides([]gtfs.Pattern{south}, mode.Bus, false, stops, kerbFrame)["s"].Right; math.Abs(got+7) > 0.1 {
		t.Errorf("southbound: %.1f m right, want -7", got)
	}
	if s, ok := stopSides([]gtfs.Pattern{north, south}, mode.Bus, false, stops, kerbFrame)["s"]; ok {
		t.Errorf("patterns pass both ways, yet the side read %v", s)
	}
	loop := busPattern(geo.Pt{Y: 0}, geo.Pt{Y: 300}, geo.Pt{X: 14, Y: 300}, geo.Pt{X: 14, Y: 0})
	if s, ok := stopSides([]gtfs.Pattern{loop}, mode.Bus, false, stops, kerbFrame)["s"]; ok {
		t.Errorf("the shape doubles back past the stop, yet the side read %v", s)
	}
}

func testFrame() geo.Frame { return geo.NewFrame(geo.LL{Lat: 40.75, Lon: -73.95}) }

func TestRareSpellingIsATypoNotAnExpansion(t *testing.T) {
	var osm [][]string
	for i := 0; i < 40; i++ {
		osm = append(osm, nameTokens("Main Street"))
	}
	osm = append(osm, nameTokens("44th Sreet"))
	e := newExpansions(osm)
	if e.plausible("st", "sreet") {
		t.Error("one 'Sreet' against forty 'Street' is a typo")
	}
	if !e.plausible("st", "street") {
		t.Error("street is what st stands for")
	}
}
