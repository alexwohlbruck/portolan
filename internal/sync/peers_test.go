package sync

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/alexwohlbruck/portolan/internal/registry"
)

func TestPeerZipsAreOverlappingNeighboursNearestFirst(t *testing.T) {
	dir := t.TempDir()
	zip := func(name string) string {
		p := filepath.Join(dir, name+".zip")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	via, rtd, bustang, mta := zip("via"), zip("rtd"), zip("bustang"), zip("mta")
	cfg := registry.Config{Feeds: map[string]registry.FeedCfg{
		"via":     {GTFS: via, BBox: []float64{-105.6, 39.6, -105.0, 40.3}},
		"rtd":     {GTFS: rtd, BBox: []float64{-105.4, 39.4, -104.6, 40.3}},
		"bustang": {GTFS: bustang, BBox: []float64{-109, 37, -102, 41}},
		"mta":     {GTFS: mta, BBox: []float64{-74.3, 40.5, -73.7, 40.9}},
		"denver":  {GTFS: rtd + "," + via, BBox: []float64{-105.6, 39.4, -104.6, 40.3}, Members: []string{"rtd", "via"}},
		"gone":    {GTFS: filepath.Join(dir, "gone.zip"), BBox: []float64{-105.6, 39.6, -105.0, 40.3}},
	}}
	if got, want := peerZips(cfg, "via"), []string{rtd, bustang}; !reflect.DeepEqual(got, want) {
		t.Errorf("peers %v, want %v", got, want)
	}
}
