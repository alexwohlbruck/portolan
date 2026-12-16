package sync

// Chart-request assembly from a registry entry — the Go port of
// tools/feed.sh `build` (plus tools/groupbuild.sh's preflight), which
// remain the prose originals. The output is an ARGV for `portolan
// chart`, not a ChartOpts: the executor runs each build as a child
// process (builds are process-isolated because chart configuration is
// process state — see `portolan serve`'s serialization note), so the
// child's own flag definitions parse everything, chart_args included.
// feed.sh does exactly the same word-splitting hand-off.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alexwohlbruck/portolan/internal/registry"
)

// buildSpec is one assembled build: the argv after "chart", and what the
// executor needs to know about the outputs.
type buildSpec struct {
	Key  string
	Argv []string
	Out  string
	Zips []string // the gtfs list, split — fingerprint inputs
}

// outPath: the entry's out, defaulting to the same convention feed.sh
// and groups.py assume (build/<key>.geojson).
func outPath(fc registry.FeedCfg, buildDir, key string) string {
	if fc.Out != "" {
		return fc.Out
	}
	return filepath.Join(buildDir, key+".geojson")
}

// assembleChart mirrors feed.sh build line by line: geometry source,
// gtfs list, window, ceded windows, style layering, streets, stops,
// export, chart_args. doc is the order-preserved registry document —
// the exclude-window scan walks entries in file order, exactly as the
// jq derivation does. exportGTFS is empty for builds that must not
// export (groups: their member zips belong to the members' own builds).
func assembleChart(doc *Obj, cfg registry.Config, key, buildDir, styleDir,
	exportGTFS string, logf func(string, ...any)) (*buildSpec, error) {
	fc, ok := cfg.Feeds[key]
	if !ok {
		return nil, fmt.Errorf("%s: not in the registry", key)
	}
	out := outPath(fc, buildDir, key)

	if fc.Corridors != "" {
		if st, err := os.Stat(fc.Corridors); err != nil || st.Size() == 0 {
			return nil, fmt.Errorf("%s: no corridor graph at %s", key, fc.Corridors)
		}
	} else {
		if st, err := os.Stat(fc.Rail); fc.Rail == "" || err != nil || st.Size() == 0 {
			return nil, fmt.Errorf("%s: no rail extract at %s", key, fc.Rail)
		}
	}
	var zips []string
	for _, part := range strings.Split(fc.GTFS, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if st, err := os.Stat(part); err != nil || st.Size() == 0 {
			return nil, fmt.Errorf("%s: no GTFS at %s", key, part)
		}
		zips = append(zips, part)
	}
	if len(zips) == 0 {
		return nil, fmt.Errorf("%s: no gtfs configured", key)
	}

	var argv []string
	if fc.Corridors != "" {
		argv = []string{"--gtfs", fc.GTFS, "--corridors", fc.Corridors, "--out", out}
	} else {
		argv = []string{"--gtfs", fc.GTFS, "--rail", fc.Rail, "--out", out}
	}
	if len(fc.BBox) == 4 {
		argv = append(argv, "--bbox", bboxArg(fc.BBox))
	}
	// a feed that also rides in GROUP builds as an overlay cedes those
	// windows — derived from the groups' gtfs lists, so it cannot rot
	// (feed.sh ~190-201). Members keep their full standalone builds.
	if ex := cededWindows(doc, key, fc.PrimaryGTFS()); ex != "" {
		argv = append(argv, "--exclude-bbox", ex)
	}
	// style: _default → member docs → overlay docs → own doc, through the
	// one Go loader (style.LoadDir) the chart child resolves --feed with
	styleFeed := key
	if names := append(append([]string(nil), fc.Members...), fc.Overlays...); len(names) > 0 {
		styleFeed = strings.Join(append(names, key), ",")
	}
	argv = append(argv, "--style-dir", styleDir, "--feed", styleFeed)
	if fc.Streets != "" {
		if st, err := os.Stat(fc.Streets); err == nil && st.Size() > 0 {
			argv = append(argv, "--streets", fc.Streets)
		} else {
			logf("%s: streets configured but missing at %s — building rail-only", key, fc.Streets)
		}
	}
	if fc.Stops != "" {
		if st, err := os.Stat(fc.Stops); err == nil && st.Size() > 0 {
			argv = append(argv, "--stops", fc.Stops)
		}
	}
	if exportGTFS != "" {
		argv = append(argv, "--export-gtfs", exportGTFS)
	}
	if fc.Stops != "" {
		if peers := peerZips(cfg, key); len(peers) > 0 {
			argv = append(argv, "--peer-gtfs", strings.Join(peers, ","))
		}
	}
	// onestop ids ride in from the registry for every zip in the build —
	// by hand this is chart --onestop (docs/SYNC.md tile contract)
	if ids := onestopArg(cfg, zips); ids != "" {
		argv = append(argv, "--onestop", ids)
	}
	// chart_args: per-feed extra chart flags, word-split exactly as the
	// shell would split them, parsed by chart's own flag set
	argv = append(argv, strings.Fields(fc.ChartArgs)...)
	return &buildSpec{Key: key, Argv: argv, Out: out, Zips: zips}, nil
}

// bboxArg formats a window the way jq's join(",") formats the registry's
// numbers — shortest float form.
func bboxArg(b []float64) string {
	parts := make([]string, len(b))
	for i, v := range b {
		parts[i] = trimFloat(v)
	}
	return strings.Join(parts, ",")
}

func trimFloat(v float64) string {
	s := fmt.Sprintf("%g", v)
	if math.Abs(v) >= 1e6 { // %g switches to exponent; bboxes never do
		s = fmt.Sprintf("%f", v)
	}
	return s
}

// cededWindows: the exclude-bbox derivation of feed.sh — every OTHER
// entry that is a group (members non-empty), does NOT list this feed as
// a member, and charts this feed's primary zip in its gtfs list, cedes
// its bbox. Windows join with ";" in registry file order.
func cededWindows(doc *Obj, key, primary string) string {
	feeds := feedsObj(doc)
	var wins []string
	for _, k := range feeds.Keys() {
		if k == key {
			continue
		}
		v, _ := feeds.Get(k)
		e, ok := v.(*Obj)
		if !ok {
			continue
		}
		members := strsOf(e, "members")
		if len(members) == 0 {
			continue
		}
		isMember := false
		for _, m := range members {
			if m == key {
				isMember = true
				break
			}
		}
		if isMember {
			continue
		}
		carries := false
		for _, p := range strings.Split(e.Str("gtfs"), ",") {
			if strings.TrimSpace(p) == primary {
				carries = true
				break
			}
		}
		if !carries {
			continue
		}
		b, ok := e.Get("bbox")
		if !ok {
			continue
		}
		arr, _ := b.([]any)
		parts := make([]string, 0, len(arr))
		for _, x := range arr {
			switch t := x.(type) {
			case json.Number:
				parts = append(parts, t.String())
			case float64:
				parts = append(parts, trimFloat(t))
			}
		}
		if len(parts) == 4 {
			wins = append(wins, strings.Join(parts, ","))
		}
	}
	return strings.Join(wins, ";")
}

// onestopArg builds the --onestop value: for each zip of the build, the
// onestop id of the registry feed whose primary gtfs is that zip, keyed
// by zip basename sans ".zip" (the key chart's flag wants).
func onestopArg(cfg registry.Config, zips []string) string {
	byPrimary := map[string]string{}
	for _, fc := range cfg.Feeds {
		if len(fc.Members) > 0 || fc.Onestop == "" {
			continue
		}
		if p := fc.PrimaryGTFS(); p != "" {
			byPrimary[p] = fc.Onestop
		}
	}
	var kv []string
	seen := map[string]bool{}
	for _, z := range zips {
		id := byPrimary[z]
		if id == "" {
			continue
		}
		k := strings.TrimSuffix(filepath.Base(z), ".zip")
		if seen[k] {
			continue
		}
		seen[k] = true
		kv = append(kv, k+"="+id)
	}
	return strings.Join(kv, ",")
}

// ---------------------------------------------------------------- merge

// mergeFC is the tools/mergefc.py port: concatenate GeoJSON
// FeatureCollections, first wins on duplicate feature id — the same OSM
// way must not enter the bundler twice, or the copies read as parallel
// tracks. Features without an id are kept unconditionally. The result
// writes to dst atomically.
func mergeFC(dst string, srcs []string) (int, error) {
	type feature struct {
		ID    any             `json:"id,omitempty"`
		Type  string          `json:"type"`
		Props json.RawMessage `json:"properties,omitempty"`
		Geom  json.RawMessage `json:"geometry"`
	}
	seen := map[string]bool{}
	var feats []feature
	for _, src := range srcs {
		raw, err := os.ReadFile(src)
		if err != nil {
			return 0, err
		}
		var fc struct {
			Features []feature `json:"features"`
		}
		if err := json.Unmarshal(raw, &fc); err != nil {
			return 0, fmt.Errorf("%s: %w", src, err)
		}
		for _, f := range fc.Features {
			if f.ID != nil {
				id := fmt.Sprint(f.ID)
				if seen[id] {
					continue
				}
				seen[id] = true
			}
			feats = append(feats, f)
		}
	}
	out := struct {
		Type     string    `json:"type"`
		Features []feature `json:"features"`
	}{Type: "FeatureCollection", Features: feats}
	raw, err := json.Marshal(out)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	if err := atomicWrite(dst, append(raw, '\n')); err != nil {
		return 0, err
	}
	return len(feats), nil
}

// featureBBox returns a feature geometry's own extent, or ok=false for a
// geometry this walk does not understand. Shared with railCovers so the
// coverage test and the clip agree on what a feature occupies.
func featureBBox(geomType string, coords json.RawMessage) (w, s, e, n float64, ok bool) {
	w, s = math.Inf(1), math.Inf(1)
	e, n = math.Inf(-1), math.Inf(-1)
	take := func(c [2]float64) {
		w, e = math.Min(w, c[0]), math.Max(e, c[0])
		s, n = math.Min(s, c[1]), math.Max(n, c[1])
	}
	switch geomType {
	case "Point":
		var p [2]float64
		if json.Unmarshal(coords, &p) != nil {
			return 0, 0, 0, 0, false
		}
		take(p)
	case "LineString", "MultiPoint":
		var pts [][2]float64
		if json.Unmarshal(coords, &pts) != nil {
			return 0, 0, 0, 0, false
		}
		for _, c := range pts {
			take(c)
		}
	case "Polygon", "MultiLineString":
		var rings [][][2]float64
		if json.Unmarshal(coords, &rings) != nil {
			return 0, 0, 0, 0, false
		}
		for _, r := range rings {
			for _, c := range r {
				take(c)
			}
		}
	case "MultiPolygon":
		var polys [][][][2]float64
		if json.Unmarshal(coords, &polys) != nil {
			return 0, 0, 0, 0, false
		}
		for _, poly := range polys {
			for _, r := range poly {
				for _, c := range r {
					take(c)
				}
			}
		}
	default:
		return 0, 0, 0, 0, false
	}
	return w, s, e, n, !math.IsInf(w, 1)
}

// clipFC is mergeFC with a window: only features whose own extent meets the
// bbox are kept. Clipping rather than merging matters for memory — the
// Northeast Corridor's rail extract is 166 MB, and a feed that merged the
// whole thing to reach its own corner would chart as heavily as the whole
// corridor does. A feature straddling the edge is kept whole; the chart
// clips geometry itself.
func clipFC(dst string, srcs []string, bbox []float64) (int, error) {
	if len(bbox) != 4 {
		return mergeFC(dst, srcs)
	}
	type feature struct {
		ID    any             `json:"id,omitempty"`
		Type  string          `json:"type"`
		Props json.RawMessage `json:"properties,omitempty"`
		Geom  json.RawMessage `json:"geometry"`
	}
	seen := map[string]bool{}
	var feats []feature
	for _, src := range srcs {
		raw, err := os.ReadFile(src)
		if err != nil {
			return 0, err
		}
		// The geometry is decoded ONCE, as the raw message that goes back
		// out. An earlier cut of this embedded `feature` beside a second
		// field also tagged "geometry"; Go resolves that conflict in favour
		// of the shallower field, so the embedded one stayed nil and every
		// clipped feature was written with "geometry":null. The extract had
		// the right ways in it and no shape at all, and the chart reported
		// "no regular-service rail ways".
		var fc struct {
			Features []feature `json:"features"`
		}
		if err := json.Unmarshal(raw, &fc); err != nil {
			return 0, fmt.Errorf("%s: %w", src, err)
		}
		for _, f := range fc.Features {
			var g struct {
				Type        string          `json:"type"`
				Coordinates json.RawMessage `json:"coordinates"`
			}
			if len(f.Geom) == 0 || json.Unmarshal(f.Geom, &g) != nil {
				continue
			}
			w, s2, e, n, ok := featureBBox(g.Type, g.Coordinates)
			if !ok || w > bbox[2] || e < bbox[0] || s2 > bbox[3] || n < bbox[1] {
				continue
			}
			if f.ID != nil {
				id := fmt.Sprint(f.ID)
				if seen[id] {
					continue
				}
				seen[id] = true
			}
			feats = append(feats, f)
		}
	}
	out := struct {
		Type     string    `json:"type"`
		Features []feature `json:"features"`
	}{Type: "FeatureCollection", Features: feats}
	raw, err := json.Marshal(out)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	if err := atomicWrite(dst, append(raw, '\n')); err != nil {
		return 0, err
	}
	return len(feats), nil
}

// ------------------------------------------------------------ preflight

// groupPreflight is groupbuild.sh's per-group preparation, minus the
// network calls sync must never make: a rail extract that is missing or
// does not cover the window is MERGED from the members' (and overlays')
// own extracts instead of fetched from Overpass; a missing stops extract
// merges the same way; streets_from merges into streets (mergefc, as the
// shell does). Merged extracts overlap where windows meet — mergeFC's
// id-dedup is what keeps the shared way single.
// feedPreflight prepares a PLAIN feed the way groupPreflight prepares a
// group: if its rail extract does not cover its window, cut one that does.
// A group merges from its members; a lone feed has none, so it borrows from
// any feed in the registry whose extract already covers the window — the
// regional group's, in practice — and clips that to its own box.
//
// This exists because a window and an extract have to agree. Widening
// Metro-North to the railroad it actually runs is useless while its extract
// still stops at the New York City line, and sync must never call Overpass.
func feedPreflight(cfg registry.Config, key, buildDir string,
	logf func(string, ...any)) error {
	fc := cfg.Feeds[key]
	if fc.Rail == "" || len(fc.BBox) != 4 {
		return nil
	}
	covers, have := railStats(fc.Rail, fc.BBox)
	if covers {
		return nil
	}
	// A GROUP THIS FEED BELONGS TO FIRST. Its extract covers every member by
	// construction and carries the same kind of railway, which no other test
	// here can tell. Ranking by window size instead cut Metro-North's rail
	// from a national intercity BUS feed — the widest window in the registry
	// — and the build died with "no regular-service rail ways".
	//
	// Failing that, the SMALLEST covering extract whose own window covers
	// this feed's window: a minimal superset of this feed's own window is far
	// likelier to be the regional railway it runs on than some continental
	// network that happens to enclose it. Requiring other.BBox to cover
	// fc.BBox also stops an unrelated metro group whose extract happens to
	// carry stray continental ways (e.g. an Amtrak overlay) from matching on
	// bounding-box extent alone.
	type cand struct {
		path  string
		area  float64
		owned bool // an extract belonging to a group this feed is a member of
	}
	// Rank first, read after. The ranking keys — window area and group
	// membership — come from the registry alone, so the candidates can be
	// ordered before a single file is opened and railStats (a full read
	// of each extract) tested in rank order, stopping at the first hit.
	// The old shape tested coverage on every extract in the registry —
	// gigabytes of reads to pick the one file the sort would choose
	// anyway. Feeds iterate in sorted key order and the sort is stable,
	// so a tie between equally-ranked extracts lands deterministically.
	var cands []cand
	byPath := map[string]int{}
	feedKeys := make([]string, 0, len(cfg.Feeds))
	for k := range cfg.Feeds {
		feedKeys = append(feedKeys, k)
	}
	sort.Strings(feedKeys)
	for _, fk := range feedKeys {
		other := cfg.Feeds[fk]
		p := other.Rail
		if p == "" || p == fc.Rail {
			continue
		}
		if !bboxCovers(other.BBox, fc.BBox) {
			continue
		}
		if st, err := os.Stat(p); err != nil || st.Size() == 0 {
			continue
		}
		a := (other.BBox[2] - other.BBox[0]) * (other.BBox[3] - other.BBox[1])
		owned := false
		for _, m := range other.Members {
			if m == key {
				owned = true
				break
			}
		}
		c := cand{p, a, owned}
		if idx, exists := byPath[p]; exists {
			prev := cands[idx]
			if (c.owned && !prev.owned) || (c.owned == prev.owned && c.area < prev.area) {
				cands[idx] = c
			}
			continue
		}
		byPath[p] = len(cands)
		cands = append(cands, c)
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].owned != cands[j].owned {
			return cands[i].owned
		}
		return cands[i].area < cands[j].area
	})
	for _, c := range cands {
		ok, inBBox := railStats(c.path, fc.BBox)
		if !ok || inBBox == 0 || inBBox < have {
			continue
		}
		dst := fc.Rail
		if !strings.HasPrefix(dst, "build/") {
			dst = filepath.Join(buildDir, key+"-rail.geojson")
		}
		n, err := clipFC(dst, []string{c.path}, fc.BBox)
		if err != nil {
			return fmt.Errorf("%s: clipping rail extract: %w", key, err)
		}
		logf("%s: cut a rail extract to its window from %s (%d ways) — sync never calls Overpass", key, c.path, n)
		return nil
	}
	// Nothing to cut from. The feed keeps the extract it has and draws
	// what that covers, which is what it did before this step existed —
	// a partial railroad beats refusing to build. Continental feeds are
	// the normal case here: Amtrak's and VIA's windows are larger than
	// any single extract in the registry.
	logf("%s: window reaches past its rail extract and nothing else covers it — drawing what the extract has", key)
	return nil
}

func groupPreflight(cfg registry.Config, key, buildDir string,
	logf func(string, ...any)) error {
	fc := cfg.Feeds[key]
	tied := append(append([]string(nil), fc.Members...), fc.Overlays...)

	collect := func(pathOf func(registry.FeedCfg) string) []string {
		var srcs []string
		seen := map[string]bool{}
		for _, m := range tied {
			mc, ok := cfg.Feeds[m]
			if !ok {
				continue
			}
			p := pathOf(mc)
			if p == "" || seen[p] {
				continue
			}
			if st, err := os.Stat(p); err != nil || st.Size() == 0 {
				continue
			}
			seen[p] = true
			srcs = append(srcs, p)
		}
		return srcs
	}

	if fc.Rail != "" && !railCovers(fc.Rail, fc.BBox) {
		srcs := collect(func(m registry.FeedCfg) string { return m.Rail })
		if len(srcs) == 0 {
			return fmt.Errorf("%s: rail extract at %s does not cover the window and no member extract exists to merge", key, fc.Rail)
		}
		// clipped to the group's window, not merged whole: an overlay's
		// extract is continental (Amtrak's is the whole US rail network,
		// ~371k ways), and charting every group against all of it is what
		// OOM-killed Denver, Boston, San Diego, St. Louis and Toronto
		n, err := clipFC(fc.Rail, srcs, fc.BBox)
		if err != nil {
			return fmt.Errorf("%s: merging rail extracts: %w", key, err)
		}
		logf("%s: merged rail extract from %d member extracts, clipped to its window (%d ways) — sync never calls Overpass", key, len(srcs), n)
	}
	if fc.Stops != "" {
		if st, err := os.Stat(fc.Stops); err != nil || st.Size() == 0 {
			if srcs := collect(func(m registry.FeedCfg) string { return m.Stops }); len(srcs) > 0 {
				n, err := clipFC(fc.Stops, srcs, fc.BBox)
				if err != nil {
					return fmt.Errorf("%s: merging stops extracts: %w", key, err)
				}
				logf("%s: merged stops extract from %d member extracts (%d stops)", key, len(srcs), n)
			}
		}
	}
	// members with DIFFERENT street extracts need one merged extract, or
	// the group draws only the buses of whichever member's file it names
	if len(fc.StreetsFrom) > 0 && fc.Streets != "" {
		if st, err := os.Stat(fc.Streets); err != nil || st.Size() == 0 {
			// a missing source costs that member its buses, not the whole
			// group its map: a standalone feed with no streets builds
			// rail-only, and so does this part of a group. Failing here
			// took Chicago's CTA, Metra and South Shore off the map over
			// one never-cut extract for Metra, which runs no buses.
			var have []string
			for _, p := range fc.StreetsFrom {
				if st, err := os.Stat(p); err != nil || st.Size() == 0 {
					logf("%s: streets source missing at %s — its buses are left out", key, p)
					continue
				}
				have = append(have, p)
			}
			if len(have) > 0 {
				n, err := mergeFC(fc.Streets, have)
				if err != nil {
					return fmt.Errorf("%s: merging streets: %w", key, err)
				}
				logf("%s: merged streets from %v (%d ways)", key, have, n)
			}
		}
	}
	return nil
}

// bboxCovers reports whether outer covers inner within the same 0.05° slack
// railCovers uses.
func bboxCovers(outer, inner []float64) bool {
	return len(outer) == 4 && len(inner) == 4 &&
		outer[0]-0.05 <= inner[0] &&
		outer[1]-0.05 <= inner[1] &&
		outer[2]+0.05 >= inner[2] &&
		outer[3]+0.05 >= inner[3]
}

// railCovers ports groupbuild.sh's coverage check: the extract exists,
// is more than trivially small, and its feature extent covers the
// group's bbox within 0.05 degrees of slack.
func railCovers(path string, bbox []float64) bool {
	covers, _ := railStats(path, bbox)
	return covers
}

// railStats streams a GeoJSON rail extract once and returns whether its
// LineString/MultiLineString extent covers bbox (with 0.05° slack and a
// 2 KB floor, matching railCovers) plus the deduplicated count of features
// whose own extent meets bbox (matching clipFC).
func railStats(path string, bbox []float64) (covers bool, inBBox int) {
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 {
		return false, 0
	}
	if len(bbox) != 4 {
		return st.Size() >= 2048, 0
	}
	// Streamed, one feature at a time: this is a predicate over a file
	// that can be hundreds of MB, and the whole-collection Unmarshal
	// it replaces held file + decoded copy live at once — per candidate,
	// inside feedPreflight's scan. Any malformed input answers false,
	// exactly as the Unmarshal did.
	f, err := os.Open(path)
	if err != nil {
		return false, 0
	}
	defer f.Close()
	dec := json.NewDecoder(bufio.NewReaderSize(f, 1<<20))
	t, err := dec.Token()
	if err != nil {
		return false, 0
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return false, 0
	}
	w, s := math.Inf(1), math.Inf(1)
	e, n := math.Inf(-1), math.Inf(-1)
	take := func(c [2]float64) {
		w = math.Min(w, c[0])
		e = math.Max(e, c[0])
		s = math.Min(s, c[1])
		n = math.Max(n, c[1])
	}
	seen := map[string]bool{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return false, 0
		}
		key, _ := kt.(string)
		if key != "features" {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return false, 0
			}
			continue
		}
		at, err := dec.Token()
		if err != nil {
			return false, 0
		}
		if d, ok := at.(json.Delim); !ok || d != '[' {
			return false, 0
		}
		for dec.More() {
			var ft struct {
				ID       any `json:"id"`
				Geometry struct {
					Type        string          `json:"type"`
					Coordinates json.RawMessage `json:"coordinates"`
				} `json:"geometry"`
			}
			if dec.Decode(&ft) != nil {
				return false, 0
			}
			fw, fs, fe, fn, ok := featureBBox(ft.Geometry.Type, ft.Geometry.Coordinates)
			if !ok {
				continue
			}
			if ft.Geometry.Type == "LineString" || ft.Geometry.Type == "MultiLineString" {
				take([2]float64{fw, fs})
				take([2]float64{fe, fn})
			}
			if !(fw > bbox[2] || fe < bbox[0] || fs > bbox[3] || fn < bbox[1]) {
				if ft.ID != nil {
					id := fmt.Sprint(ft.ID)
					if seen[id] {
						continue
					}
					seen[id] = true
				}
				inBBox++
			}
		}
		if _, err := dec.Token(); err != nil { // closing ]
			return false, 0
		}
	}
	if _, err := dec.Token(); err != nil { // closing }
		return false, 0
	}
	if _, err := dec.Token(); err != io.EOF { // trailing garbage failed Unmarshal too
		return false, 0
	}
	covers = st.Size() >= 2048 && w-0.05 <= bbox[0] && s-0.05 <= bbox[1] && e+0.05 >= bbox[2] && n+0.05 >= bbox[3]
	return covers, inBBox
}

// maxPeers bounds how many neighbours a build reads stops from: a
// national feed overlaps every city in the registry.
const maxPeers = 48

// peerZips lists the primary zip of every other feed whose window
// overlaps this one's, nearest first. Chart reads only their stops.txt,
// as a second opinion on where a shared bus stop stands.
func peerZips(cfg registry.Config, key string) []string {
	fc := cfg.Feeds[key]
	if len(fc.BBox) != 4 {
		return nil
	}
	own := map[string]bool{}
	for _, p := range strings.Split(fc.GTFS, ",") {
		own[strings.TrimSpace(p)] = true
	}
	mid := func(b []float64) (float64, float64) { return (b[0] + b[2]) / 2, (b[1] + b[3]) / 2 }
	x0, y0 := mid(fc.BBox)
	type peer struct {
		zip  string
		dist float64
	}
	var peers []peer
	seen := map[string]bool{}
	for k, o := range cfg.Feeds {
		zip := o.PrimaryGTFS()
		if k == key || len(o.Members) > 0 || len(o.BBox) != 4 || zip == "" || own[zip] || seen[zip] {
			continue
		}
		if o.BBox[0] > fc.BBox[2] || o.BBox[2] < fc.BBox[0] || o.BBox[1] > fc.BBox[3] || o.BBox[3] < fc.BBox[1] {
			continue
		}
		if st, err := os.Stat(zip); err != nil || st.Size() == 0 {
			continue
		}
		seen[zip] = true
		x, y := mid(o.BBox)
		peers = append(peers, peer{zip, math.Hypot(x-x0, y-y0)})
	}
	sort.Slice(peers, func(i, j int) bool {
		if peers[i].dist != peers[j].dist {
			return peers[i].dist < peers[j].dist
		}
		return peers[i].zip < peers[j].zip
	})
	if len(peers) > maxPeers {
		peers = peers[:maxPeers]
	}
	out := make([]string, len(peers))
	for i, p := range peers {
		out[i] = p.zip
	}
	return out
}
