package engine

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"git.marcorealacci.me/marcorealacci/tramite/internal/config"
)

// Paces of previous days become the usual pace per hour; days beyond
// history_days are dropped.
func TestPaceHistory(t *testing.T) {
	dir := t.TempDir()
	s := NewSource(config.Source{ID: "rome", PositionEstimate: config.PositionEstimate{Enabled: true, HistoryDays: 2}}, dir)
	ab, cd := pair{"A", "B"}, pair{"C", "D"}
	pairs := []pair{ab, cd}
	write := func(day string, xs ...daySample) {
		if err := writePaces(filepath.Join(dir, "paces", day+".tsv.gz"), xs, pairs); err != nil {
			t.Fatal(err)
		}
	}
	write("20261112", daySample{0, 8, 100}, daySample{0, 8, 120}, daySample{1, 9, 50})
	write("20261111", daySample{0, 8, 200}, daySample{0, 17, 300})
	write("20261101", daySample{0, 8, 999})
	h := s.readHistory(20261113)
	if got := h[ab][8]; got != 120 {
		t.Fatalf("A-B at 8: %v, want the median of 100, 120, 200", got)
	}
	if got := h[ab][24]; got != 160 {
		t.Fatalf("A-B at any hour: %v", got)
	}
	if !math.IsNaN(float64(h[ab][9])) || h[cd][9] != 50 {
		t.Fatalf("hours without paces: %v %v", h[ab][9], h[cd][9])
	}
	if _, err := os.Stat(filepath.Join(dir, "paces", "20261101.tsv.gz")); !os.IsNotExist(err) {
		t.Fatal("a day beyond history_days was kept")
	}
}
