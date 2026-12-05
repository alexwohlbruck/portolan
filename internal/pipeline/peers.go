package pipeline

import (
	"archive/zip"
	"encoding/csv"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/alexwohlbruck/portolan/internal/geo"
)

// peerStops is where neighbouring feeds file each stop code. Operators
// that share a street share its poles and the numbers on them, so a
// neighbour's copy of a stop is a second opinion on where it stands.
type peerStops map[string][]geo.LL

func (p peerStops) near(code string, at geo.LL, within float64) bool {
	for _, ll := range p[code] {
		if metersBetween(ll, at) <= within {
			return true
		}
	}
	return false
}

// loadPeerStops reads the coded stops of every zip in the comma list. A
// peer is evidence, not an input: one that cannot be read is skipped.
func loadPeerStops(paths string, bbox []float64, logf func(string, ...any)) peerStops {
	out := peerStops{}
	for _, p := range strings.Split(paths, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if err := readPeerStops(p, bbox, out); err != nil {
			logf("peer feed %s skipped: %v", p, err)
		}
	}
	return out
}

func readPeerStops(path string, bbox []float64, out peerStops) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, e := range zr.File {
		if filepath.Base(e.Name) != "stops.txt" {
			continue
		}
		r, err := e.Open()
		if err != nil {
			return err
		}
		defer r.Close()
		return peerStopRows(r, bbox, out)
	}
	return nil
}

func peerStopRows(r io.Reader, bbox []float64, out peerStops) error {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	head, err := cr.Read()
	if err != nil {
		return err
	}
	col := map[string]int{}
	for i, h := range head {
		col[strings.TrimSpace(strings.TrimPrefix(h, "\xef\xbb\xbf"))] = i
	}
	ci, ok1 := col["stop_code"]
	la, ok2 := col["stop_lat"]
	lo, ok3 := col["stop_lon"]
	if !ok1 || !ok2 || !ok3 {
		return nil
	}
	for {
		row, err := cr.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if len(row) <= ci || len(row) <= la || len(row) <= lo {
			continue
		}
		code := strings.TrimSpace(row[ci])
		lat, e1 := strconv.ParseFloat(strings.TrimSpace(row[la]), 64)
		lon, e2 := strconv.ParseFloat(strings.TrimSpace(row[lo]), 64)
		if code == "" || e1 != nil || e2 != nil {
			continue
		}
		if len(bbox) == 4 && (lon < bbox[0] || lon > bbox[2] || lat < bbox[1] || lat > bbox[3]) {
			continue
		}
		out[code] = append(out[code], geo.LL{Lon: lon, Lat: lat})
	}
}
