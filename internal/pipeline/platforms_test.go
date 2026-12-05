package pipeline

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/gtfs"
)

// platformAt is a 30 m platform beside a track running north up x = 0,
// its near edge x metres right of it and its south end at y.
func platformAt(id string, x, y float64) OSMPlatform {
	p := OSMPlatform{ID: id}
	for _, c := range [][2]float64{{x, y}, {x + 3, y}, {x + 3, y + 30}, {x, y + 30}, {x, y}} {
		p.Ring = append(p.Ring, kerbFrame.ToLL(geo.Pt{X: c[0], Y: c[1]}))
	}
	return p
}

func tramStopAt(x, y float64) (map[string]gtfs.Stop, map[string]stopSide) {
	return map[string]gtfs.Stop{"s": {LL: kerbFrame.ToLL(geo.Pt{X: x, Y: y})}},
		map[string]stopSide{"s": {At: geo.Pt{Y: y}, Dir: geo.Pt{Y: 1}, Right: x}}
}

// Charlotte files Hawthorne & 8th 38 m up the street from its platform.
func TestTramStopMovesOntoItsPlatform(t *testing.T) {
	stops, sides := tramStopAt(1, 68)
	got, ok := platformPositions(stops, []OSMPlatform{platformAt("way/1", 2, 0)}, sides, kerbFrame)["s"]
	if !ok {
		t.Fatal("stop 38 m off its platform stayed put")
	}
	if p := kerbFrame.ToXY(got); p.Y > 30 || p.Y < 15 || math.Abs(p.X-3.5) > 2 {
		t.Errorf("placed at %.1f, %.1f, want just inside the platform's near end", p.X, p.Y)
	}
}

func TestTramStopStaysWhere(t *testing.T) {
	own := platformAt("way/1", 2, 0)
	busMall, subway := platformAt("way/8", 0, 55), platformAt("way/9", 2, 0)
	busMall.Other, subway.Other = true, true
	cases := []struct {
		name  string
		y     float64
		plats []OSMPlatform
	}{
		{"it is already on the platform", 35, []OSMPlatform{own}},
		{"two platforms are as near", 68, []OSMPlatform{own, platformAt("way/2", -5, 0)}},
		{"the platform is on another street", 68, []OSMPlatform{platformAt("way/3", 30, 20)}},
		{"the platform is out of reach", 90, []OSMPlatform{own}},
		{"it is on a bus mall's platform", 68, []OSMPlatform{own, busMall}},
		{"the only platform near is a subway's", 68, []OSMPlatform{subway}},
	}
	for _, c := range cases {
		stops, sides := tramStopAt(1, c.y)
		if p := platformPositions(stops, c.plats, sides, kerbFrame); len(p) != 0 {
			t.Errorf("moved though %s: %v", c.name, p)
		}
	}
}

func TestLoadOSMPlatformsReadsOutlines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stops.geojson")
	doc := `{"type":"FeatureCollection","features":[
{"type":"Feature","id":"way/1","properties":{"footprint":[[-80.84,35.22],[-80.84,35.2203]],"other_mode":false},"geometry":{"type":"Point","coordinates":[-80.84,35.22015]}},
{"type":"Feature","id":"way/2","properties":{"footprint":[[-80.85,35.22],[-80.85,35.2203]],"other_mode":true},"geometry":{"type":"Point","coordinates":[-80.85,35.22015]}},
{"type":"Feature","id":"node/3","properties":{"name":"Hawthorne & 8th","railway":"tram_stop"},"geometry":{"type":"Point","coordinates":[-80.84,35.22]}}]}`
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	plats, err := LoadOSMPlatforms(path)
	if err != nil || len(plats) != 2 || plats[0].Other || !plats[1].Other || len(plats[0].Ring) != 2 {
		t.Fatalf("platforms %v, err %v", plats, err)
	}
	stops, err := LoadOSMStops(path)
	if err != nil || len(stops) != 1 || stops[0].ID != "node/3" {
		t.Errorf("an outline entered the name match: %v, err %v", stops, err)
	}
}
