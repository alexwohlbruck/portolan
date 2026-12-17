// Package osm loads a rail extract from GeoJSON (osmtogeojson/Overpass
// output). portolan reads OSM directly — the old pipeline's dependence on a
// pre-imported database left whole cities (Chicago) without track data.
package osm

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"github.com/alexwohlbruck/portolan/internal/geo"
)

type Way struct {
	ID     string
	Coords []geo.LL
	Tags   map[string]string
}

var railValues = map[string]bool{
	"rail": true, "subway": true, "light_rail": true, "tram": true,
	"monorail": true, "funicular": true, "narrow_gauge": true,
}

// aerialValues: cable-supported passenger modes. They carry no railway tag
// at all, so they get a synthetic railway class "aerial" — one string the
// whole pipeline (wayRailClass, classCompat) already knows how to key on.
// Drag/tow lifts are excluded: nobody rides a T-bar to work.
var aerialValues = map[string]bool{
	"cable_car": true, "gondola": true, "mixed_lift": true,
}

// Load reads a GeoJSON FeatureCollection and keeps regular-service rail
// LineStrings: railway ∈ {rail,subway,light_rail,tram,monorail,funicular,
// narrow_gauge} plus aerialway cable modes, no service tag
// (yards/sidings/spurs excluded at the door — LESSONS: >4 strands are yards)
// — EXCEPT service=crossover: crossovers are the short links BETWEEN running
// tracks. They add no corridor geometry (no new strands), but without them
// the graph loses the connectivity that real trains use — the Manhattan
// Bridge tracks reach Broadway only through one, and dropping it forced
// whole patterns onto the wrong track pair and into phantom gap bridges.
func Load(path string) ([]Way, error) {
	regular, _, err := LoadWithService(path)
	return regular, err
}

// LoadWithService reads the extract ONCE and splits rail ways into the
// regular-service pool (exactly Load's output — same order, same synthetic
// f<i> ids) and the service pool: yard/siding/spur trackage that the strand
// and twin pools must never see but the yard detector and the match graph
// want. One parse — the extract is tens of MB and every feed pays for a
// re-read.
// optStr decodes a JSON string and silently ignores non-string values
// (matching the old `if s, ok := v.(string); ok` filter without allocating
// a map[string]any per feature).
type optStr string

func (s *optStr) UnmarshalJSON(b []byte) error {
	if len(b) >= 2 && b[0] == '"' && b[len(b)-1] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err == nil {
			*s = optStr(v)
		}
	}
	return nil
}

type wayProps struct {
	Railway   optStr `json:"railway"`
	Aerialway optStr `json:"aerialway"`
	Route     optStr `json:"route"`
	Service   optStr `json:"service"`
	Bridge    optStr `json:"bridge"`
	Tunnel    optStr `json:"tunnel"`
	Layer     optStr `json:"layer"`
	Highway   optStr `json:"highway"`
}

func (p *wayProps) toMap(railway string) map[string]string {
	m := make(map[string]string, 4)
	if railway != "" {
		m["railway"] = railway
	}
	if p.Service != "" {
		m["service"] = string(p.Service)
	}
	if p.Bridge != "" {
		m["bridge"] = string(p.Bridge)
	}
	if p.Tunnel != "" {
		m["tunnel"] = string(p.Tunnel)
	}
	if p.Layer != "" {
		m["layer"] = string(p.Layer)
	}
	if p.Aerialway != "" {
		m["aerialway"] = string(p.Aerialway)
	}
	if p.Route != "" {
		m["route"] = string(p.Route)
	}
	if p.Highway != "" {
		m["highway"] = string(p.Highway)
	}
	return m
}

type rawFeature struct {
	ID       any      `json:"id"`
	Props    wayProps `json:"properties"`
	Geometry struct {
		Type   string          `json:"type"`
		Coords json.RawMessage `json:"coordinates"`
	} `json:"geometry"`
}

// streamFeatures streams a GeoJSON FeatureCollection feature-by-feature without
// buffering the entire file + parsed AST in memory at once (critical for
// 200+ MB national rail and city street extracts).
func streamFeatures(path string, fn func(i int, f *rawFeature)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	dec := json.NewDecoder(bufio.NewReaderSize(file, 256*1024))
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("osm: %s: %w", path, err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("osm: %s: expected JSON object", path)
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("osm: %s: %w", path, err)
		}
		key, _ := keyTok.(string)
		if key != "features" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return fmt.Errorf("osm: %s: %w", path, err)
			}
			continue
		}
		arrTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("osm: %s: %w", path, err)
		}
		if d, ok := arrTok.(json.Delim); !ok || d != '[' {
			return nil
		}
		i := 0
		for dec.More() {
			var f rawFeature
			if err := dec.Decode(&f); err != nil {
				return fmt.Errorf("osm: %s: %w", path, err)
			}
			fn(i, &f)
			i++
		}
		_, _ = dec.Token() // closing ']'
	}
	return nil
}

func decodeLineCoords(raw json.RawMessage) ([]geo.LL, bool) {
	var coords [][2]float64
	if err := json.Unmarshal(raw, &coords); err != nil || len(coords) < 2 {
		return nil, false
	}
	lls := make([]geo.LL, len(coords))
	for j, c := range coords {
		lls[j] = geo.LL{Lon: c[0], Lat: c[1]}
	}
	return lls, true
}

func LoadWithService(path string) (regular, service []Way, err error) {
	err = streamFeatures(path, func(i int, f *rawFeature) {
		if f.Geometry.Type != "LineString" {
			return
		}
		rw := string(f.Props.Railway)
		if !railValues[rw] {
			switch {
			case aerialValues[string(f.Props.Aerialway)]:
				rw = "aerial"
			case string(f.Props.Route) == "ferry":
				rw = "seaway"
			default:
				return
			}
		}
		lls, ok := decodeLineCoords(f.Geometry.Coords)
		if !ok {
			return
		}
		id := fmt.Sprint(f.ID)
		if id == "<nil>" || id == "" {
			id = "f" + strconv.Itoa(i)
		}
		w := Way{ID: id, Coords: lls, Tags: f.Props.toMap(rw)}
		if s := string(f.Props.Service); s != "" && s != "crossover" {
			service = append(service, w)
		} else {
			regular = append(regular, w)
		}
	})
	return regular, service, err
}

// streetValues: highway classes buses ride. Service ways, footways and
// paths stay out — a bus terminal loop is furniture, not corridor.
var streetValues = map[string]bool{
	"motorway": true, "trunk": true, "primary": true, "secondary": true,
	"tertiary": true, "unclassified": true, "residential": true,
	"living_street": true, "busway": true, "bus_guideway": true,
	"motorway_link": true, "trunk_link": true, "primary_link": true,
	"secondary_link": true, "tertiary_link": true,
}

// LoadStreets reads a street extract for bus matching. Every kept way gets
// the synthetic railway class "street" — one string classCompat keys on,
// exactly like "aerial" — so downstream code never grows a second tag
// vocabulary. Streets are already drawn road centerlines: no strands, no
// refinement ride on them.
func LoadStreets(path string) ([]Way, error) {
	var out []Way
	err := streamFeatures(path, func(i int, f *rawFeature) {
		if f.Geometry.Type != "LineString" {
			return
		}
		if !streetValues[string(f.Props.Highway)] {
			return
		}
		lls, ok := decodeLineCoords(f.Geometry.Coords)
		if !ok {
			return
		}
		id := fmt.Sprint(f.ID)
		if id == "<nil>" || id == "" {
			id = "s" + strconv.Itoa(i)
		}
		out = append(out, Way{ID: id, Coords: lls, Tags: f.Props.toMap("street")})
	})
	return out, err
}
