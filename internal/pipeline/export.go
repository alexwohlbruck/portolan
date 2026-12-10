package pipeline

// EXPORT: the modified GTFS half of a region build. MATCH has already
// worked out where every pattern's track actually runs — the wobbly
// shapes.txt polyline snapped onto OSM rail, cleaned, and healed across
// gaps. Exporting writes each SOURCE feed back out as a zip whose
// shapes.txt carries that matched geometry, so the adjusted feeds remain
// valid GTFS (trips.txt still references the same shape ids) and any
// downstream consumer sees lines that sit on real track.
//
// Only whole shapes are replaced: a pattern clipped at the region bbox
// ("#clipN" suffix) is a partial walk of its shape, and stitching a
// half-matched shape onto its untouched remainder would kink at the seam.
// Those shapes keep their original rows, and the count is reported.

import (
	"archive/zip"
	"bufio"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/alexwohlbruck/portolan/internal/geo"
	"github.com/alexwohlbruck/portolan/internal/stages"
	"github.com/alexwohlbruck/portolan/internal/style"
)

// exportGTFS writes one adjusted zip per source feed into dir. gtfsList is
// ChartOpts.GTFS verbatim — the comma order defines the f<i>: route
// prefixes, which is how each path finds its way home.
func exportGTFS(dir, gtfsList string, paths []stages.Path, frame geo.Frame,
	sty *style.Set, logf func(string, ...any)) error {

	srcs := strings.Split(gtfsList, ",")
	// (feed index, shape id) → matched geometry; first path wins when two
	// routes ride one shape — MATCH is deterministic per pattern, so any
	// later duplicate is the same walk again.
	type key struct {
		feed  int
		shape string
	}
	geom := map[key][]geo.LL{}
	clipped := map[key]bool{}
	for _, p := range paths {
		fi := feedIndexOf(p.Pattern.Route.ID)
		if fi >= len(srcs) {
			continue
		}
		sid := p.Pattern.ShapeID
		if base, _, isClip := strings.Cut(sid, "#clip"); isClip {
			clipped[key{fi, base}] = true
			continue
		}
		if base, _, isExc := strings.Cut(sid, "#exc"); isExc {
			clipped[key{fi, base}] = true
			continue
		}
		k := key{fi, sid}
		if _, ok := geom[k]; ok || p.Line == nil || len(p.Line.Pts) < 2 {
			continue
		}
		lls := make([]geo.LL, len(p.Line.Pts))
		for i, pt := range p.Line.Pts {
			lls[i] = frame.ToLL(pt)
		}
		geom[k] = lls
	}

	// One tariff for the whole feed, built once: it is network-wide by
	// construction, so it does not vary per source zip.
	var fares map[string]string
	if sty != nil {
		var err error
		if fares, err = buildFares(sty.Fares); err != nil {
			return fmt.Errorf("export: %w", err)
		}
		if len(fares) > 0 {
			logf("export: fares — %s", fareSummary(sty.Fares))
		}
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for fi, src := range srcs {
		src = strings.TrimSpace(src)
		shapes := map[string][]geo.LL{}
		nclip := 0
		for k, g := range geom {
			if k.feed == fi {
				shapes[k.shape] = g
			}
		}
		for k := range clipped {
			if k.feed == fi {
				nclip++
			}
		}
		out := filepath.Join(dir, filepath.Base(src))
		// Transfers are rebuilt per SOURCE zip, unlike fares: the
		// derivation reads that feed's own stops and declared transfers,
		// so an overlay's stations never forbid the base feed's.
		var transfers string
		if sty != nil {
			body, n, err := buildTransfers(src, sty.Transfers)
			if err != nil {
				return fmt.Errorf("export %s: transfers: %w", src, err)
			}
			transfers = body
			if transfers != "" {
				logf("export: %s — transfers rewritten, %d gated pairs forbidden", out, n)
			}
		}
		dirs, err := resolveDirections(src, style.Active())
		if err != nil {
			return fmt.Errorf("export %s: reading directions: %w", src, err)
		}
		if err := rewriteZip(src, out, shapes, dirs, fares, transfers); err != nil {
			return fmt.Errorf("export %s: %w", src, err)
		}
		if len(dirs) > 0 {
			logf("export: %s — %d shapes adjusted, %d clipped shapes kept as-is, %d directions named",
				out, len(shapes), nclip, len(dirs))
		} else {
			logf("export: %s — %d shapes adjusted, %d clipped shapes kept as-is",
				out, len(shapes), nclip)
		}
	}
	return nil
}

// feedIndexOf recovers which source zip a route came from: loadFeeds
// prefixes overlay routes "f<i>:", and the base feed rides unprefixed.
func feedIndexOf(routeID string) int {
	if !strings.HasPrefix(routeID, "f") {
		return 0
	}
	pre, _, ok := strings.Cut(routeID[1:], ":")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(pre)
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// rewriteZip copies src to dst replacing shapes.txt rows for the shapes
// given; every other entry passes through byte-identical. A feed with no
// shapes.txt gains one — pfaedle-less feeds exist, and the matched walk
// is strictly better than nothing.
func rewriteZip(src, dst string, shapes map[string][]geo.LL, dirs map[dirKey]string,
	fares map[string]string, transfers string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()

	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	sawShapes := false
	sawDirections := false
	sawTransfers := false
	for _, e := range zr.File {
		name := filepath.Base(e.Name)
		r, err := e.Open()
		if err != nil {
			return err
		}
		// A curated tariff REPLACES the feed's fare tables rather than
		// joining them: the source rows are dropped here and rewritten
		// below. Interleaving two tariffs would produce a third that
		// nobody authored.
		if _, replaced := fares[name]; replaced {
			r.Close()
			continue
		}
		w, werr := zw.Create(e.Name)
		if werr != nil {
			r.Close()
			return werr
		}
		switch name {
		case "shapes.txt":
			sawShapes = true
			err = filterShapes(r, w, shapes)
		case "transfers.txt":
			// Already rebuilt from these very rows plus curation — see
			// buildTransfers. Written whole rather than merged row by row
			// because a prohibition has to be able to REMOVE a row, which
			// a merge that only ever adds cannot do.
			sawTransfers = true
			if transfers != "" {
				_, err = io.WriteString(w, transfers)
			} else {
				_, err = io.Copy(w, r)
			}
		case "directions.txt":
			// The feed already publishes one (367 of the 1499 in the fleet
			// do). Curation overrides row by row and keeps the rest, so an
			// agency that names three of four directions keeps its fourth.
			sawDirections = true
			err = mergeDirections(r, w, dirs)
		default:
			_, err = io.Copy(w, r)
		}
		r.Close()
		if err != nil {
			return err
		}
	}
	// A feed with no directions.txt gains one, which is the MTA's case and
	// the whole point: direction_id is an opaque 0/1 until something names it.
	if !sawDirections && len(dirs) > 0 {
		w, err := zw.Create("directions.txt")
		if err != nil {
			return err
		}
		if err := writeDirections(w, dirs); err != nil {
			return err
		}
	}
	// A feed that declares no transfers at all still gets the curated ones,
	// which is the case for every agency that leaves the file out.
	if !sawTransfers && transfers != "" {
		w, err := zw.Create("transfers.txt")
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, transfers); err != nil {
			return err
		}
	}
	// The curated tariff, for a feed that publishes no fares of its own —
	// the MTA's case, and why this exists. Written in a fixed order so an
	// unchanged tariff exports a byte-identical zip and sync can skip it.
	for _, name := range fareFiles {
		body, ok := fares[name]
		if !ok {
			continue
		}
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, body); err != nil {
			return err
		}
	}
	if !sawShapes && len(shapes) > 0 {
		w, err := zw.Create("shapes.txt")
		if err != nil {
			return err
		}
		if err := filterShapes(strings.NewReader(
			"shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n"), w, shapes); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// filterShapes streams shapes.txt: rows of replaced shapes are dropped,
// everything else copies through, and the new geometry is appended in the
// file's own column order. shape_dist_traveled is left empty on written
// rows — the distances of the old polyline would be lies about the new.
func filterShapes(r io.Reader, w io.Writer, shapes map[string][]geo.LL) error {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	head, err := cr.Read()
	if err != nil {
		return fmt.Errorf("shapes.txt header: %w", err)
	}
	col := map[string]int{}
	for i, h := range head {
		col[strings.TrimSpace(strings.TrimPrefix(h, "\ufeff"))] = i
	}
	idc, ok1 := col["shape_id"]
	latc, ok2 := col["shape_pt_lat"]
	lonc, ok3 := col["shape_pt_lon"]
	seqc, ok4 := col["shape_pt_sequence"]
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return fmt.Errorf("shapes.txt lacks required columns")
	}
	cw := csv.NewWriter(w)
	if err := cw.Write(head); err != nil {
		return err
	}
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if idc < len(rec) {
			if _, replaced := shapes[rec[idc]]; replaced {
				continue
			}
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	for sid, pts := range shapes {
		for i, ll := range pts {
			rec := make([]string, len(head))
			rec[idc] = sid
			rec[latc] = strconv.FormatFloat(ll.Lat, 'f', 6, 64)
			rec[lonc] = strconv.FormatFloat(ll.Lon, 'f', 6, 64)
			rec[seqc] = strconv.Itoa(i)
			if err := cw.Write(rec); err != nil {
				return err
			}
		}
	}
	cw.Flush()
	return cw.Error()
}

// ------------------------------------------------------- direction labels

// dirKey identifies one direction of one route.
type dirKey struct{ route, dir string }

// resolveDirections names each (route, direction_id) the feed carries, using
// the curation document. GTFS core has direction_id and nothing that says
// what it means; a rider at Grand Central is reading a sign that says UPTOWN,
// not one that says Woodlawn.
//
// Reads trips.txt for the pairs that actually exist and routes.txt for each
// route's agency, so an agency-level naming reaches every route it runs. A
// pair nobody named is left out rather than guessed.
func resolveDirections(zipPath string, sty *style.Set) (map[dirKey]string, error) {
	if sty == nil {
		return nil, nil
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	rows := func(table string) ([]map[string]string, error) {
		for _, e := range zr.File {
			if filepath.Base(e.Name) != table {
				continue
			}
			r, err := e.Open()
			if err != nil {
				return nil, err
			}
			defer r.Close()
			cr := csv.NewReader(r)
			cr.FieldsPerRecord = -1
			head, err := cr.Read()
			if err != nil {
				return nil, err
			}
			for i, h := range head {
				head[i] = strings.TrimSpace(strings.TrimPrefix(h, "\ufeff"))
			}
			var out []map[string]string
			for {
				rec, err := cr.Read()
				if err != nil {
					return out, nil
				}
				m := map[string]string{}
				for i, h := range head {
					if i < len(rec) {
						m[h] = strings.TrimSpace(rec[i])
					}
				}
				out = append(out, m)
			}
		}
		return nil, nil
	}

	routes, err := rows("routes.txt")
	if err != nil {
		return nil, err
	}
	// route id → every identifier curation might name it by, and its agency
	ids := map[string][]string{}
	agency := map[string][]string{}
	for _, r := range routes {
		id := r["route_id"]
		if id == "" {
			continue
		}
		ids[id] = []string{id, r["route_short_name"], r["route_long_name"]}
		agency[id] = []string{r["agency_id"]}
	}

	trips, err := rows("trips.txt")
	if err != nil {
		return nil, err
	}
	out := map[dirKey]string{}
	for _, t := range trips {
		k := dirKey{t["route_id"], t["direction_id"]}
		if k.route == "" || k.dir == "" {
			continue
		}
		if _, done := out[k]; done {
			continue
		}
		if label, ok := sty.Direction(k.dir, ids[k.route], agency[k.route]); ok {
			out[k] = label
		}
	}
	return out, nil
}

// writeDirections emits directions.txt in the GTFS+ shape the extension
// already uses — route_id, direction_id, direction — sorted so a rebuild of
// unchanged inputs produces an unchanged file.
func writeDirections(w io.Writer, dirs map[dirKey]string) error {
	keys := make([]dirKey, 0, len(dirs))
	for k := range dirs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].route != keys[j].route {
			return keys[i].route < keys[j].route
		}
		return keys[i].dir < keys[j].dir
	})
	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"route_id", "direction_id", "direction"}); err != nil {
		return err
	}
	for _, k := range keys {
		if err := cw.Write([]string{k.route, k.dir, dirs[k]}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// mergeDirections rewrites a feed's own directions.txt, replacing the rows
// curation names and keeping every other row and column untouched. Rows we
// name that the feed does not carry are appended.
func mergeDirections(r io.Reader, w io.Writer, dirs map[dirKey]string) error {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	head, err := cr.Read()
	if err != nil {
		return fmt.Errorf("directions.txt header: %w", err)
	}
	col := map[string]int{}
	for i, h := range head {
		col[strings.TrimSpace(strings.TrimPrefix(h, "\ufeff"))] = i
	}
	rc, ok1 := col["route_id"]
	dc, ok2 := col["direction_id"]
	lc, ok3 := col["direction"]
	if !ok1 || !ok2 || !ok3 {
		// A shape we do not understand is left exactly as it is rather than
		// half-rewritten.
		cw := csv.NewWriter(w)
		if err := cw.Write(head); err != nil {
			return err
		}
		for {
			rec, err := cr.Read()
			if err != nil {
				cw.Flush()
				return cw.Error()
			}
			if err := cw.Write(rec); err != nil {
				return err
			}
		}
	}
	cw := csv.NewWriter(w)
	if err := cw.Write(head); err != nil {
		return err
	}
	seen := map[dirKey]bool{}
	for {
		rec, err := cr.Read()
		if err != nil {
			break
		}
		if rc < len(rec) && dc < len(rec) {
			k := dirKey{strings.TrimSpace(rec[rc]), strings.TrimSpace(rec[dc])}
			seen[k] = true
			if label, ok := dirs[k]; ok && lc < len(rec) {
				rec[lc] = label
			}
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	keys := make([]dirKey, 0, len(dirs))
	for k := range dirs {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].route != keys[j].route {
			return keys[i].route < keys[j].route
		}
		return keys[i].dir < keys[j].dir
	})
	for _, k := range keys {
		rec := make([]string, len(head))
		rec[rc], rec[dc], rec[lc] = k.route, k.dir, dirs[k]
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// fixExportStops writes the OSM names and pole positions into the
// exported zips' stops.txt. fixes is keyed by stop id as loadFeeds
// prefixed it ("f1:GCT" for an overlay); every other entry is copied
// through untouched. Returns how many stops changed.
func fixExportStops(dir, gtfsList string, fixes map[string]stopFix) (int, error) {
	if len(fixes) == 0 {
		return 0, nil
	}
	total := 0
	for fi, src := range strings.Split(gtfsList, ",") {
		out := filepath.Join(dir, filepath.Base(strings.TrimSpace(src)))
		if _, err := os.Stat(out); err != nil {
			continue // nothing exported for this zip
		}
		prefix := ""
		if fi > 0 {
			prefix = fmt.Sprintf("f%d:", fi)
		}
		n, err := fixStopsInZip(out, func(id string) stopFix { return fixes[prefix+id] })
		if err != nil {
			return total, fmt.Errorf("%s: %w", out, err)
		}
		total += n
	}
	return total, nil
}

func fixStopsInZip(path string, fixOf func(string) stopFix) (int, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp)
	zw := zip.NewWriter(f)
	changed := 0
	for _, e := range zr.File {
		if filepath.Base(e.Name) != "stops.txt" {
			if err := zw.Copy(e); err != nil {
				f.Close()
				return 0, err
			}
			continue
		}
		r, err := e.Open()
		if err != nil {
			f.Close()
			return 0, err
		}
		w, err := zw.Create(e.Name)
		if err != nil {
			r.Close()
			f.Close()
			return 0, err
		}
		changed, err = fixStopRows(r, w, fixOf)
		r.Close()
		if err != nil {
			f.Close()
			return 0, err
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if changed == 0 {
		return 0, nil
	}
	return changed, os.Rename(tmp, path)
}

// fixStopRows copies stops.txt, applying fixOf's name and position to
// the row of each stop_id it has one for.
func fixStopRows(r io.Reader, w io.Writer, fixOf func(string) stopFix) (int, error) {
	cr := csv.NewReader(bomless(r))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	cw := csv.NewWriter(w)
	header, err := cr.Read()
	if err != nil {
		return 0, err
	}
	col := map[string]int{}
	for i, h := range header {
		col[strings.TrimSpace(h)] = i
	}
	idCol, hasID := col["stop_id"]
	if err := cw.Write(header); err != nil {
		return 0, err
	}
	set := func(row []string, name, v string) bool {
		i, ok := col[name]
		if !ok || i >= len(row) || row[i] == v {
			return false
		}
		row[i] = v
		return true
	}
	coord := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	changed := 0
	for {
		row, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return changed, err
		}
		if hasID && idCol < len(row) {
			fx := fixOf(strings.TrimSpace(row[idCol]))
			did := fx.Name != "" && set(row, "stop_name", fx.Name)
			if fx.Moved {
				lat := set(row, "stop_lat", coord(fx.LL.Lat))
				lon := set(row, "stop_lon", coord(fx.LL.Lon))
				did = did || lat || lon
			}
			if did {
				changed++
			}
		}
		if err := cw.Write(row); err != nil {
			return changed, err
		}
	}
	cw.Flush()
	return changed, cw.Error()
}

// bomless drops a leading UTF-8 byte-order mark, which would otherwise
// glue itself to the first header name and hide the stop_id column.
func bomless(r io.Reader) io.Reader {
	br := bufio.NewReader(r)
	if b, err := br.Peek(3); err == nil && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		br.Discard(3)
	}
	return br
}
