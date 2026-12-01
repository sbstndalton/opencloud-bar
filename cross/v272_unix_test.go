//go:build !windows

package main

import (
	"os"
	"strings"
	"testing"
)

// 2.7.2: when the excludes change, a plain sync with the old ones runs first (so a deletion
// reaches the other side), then the one backed-up merge.
func TestFiltersChangeSyncsWithOldFirst(t *testing.T) {
	e, fr, f := syncRig(t, false)
	_ = os.WriteFile(e.cfg.filtersPath(f), []byte("- *.old\n"), 0o600)
	_ = os.WriteFile(e.cfg.Local(f)+"/a.txt", []byte("x"), 0o600)
	fr.lsf("a.txt\n")
	fr.bisync("", 0)
	if !e.syncFolder(f, modeNormal) {
		t.Fatalf("failed: %+v", state(e, f))
	}
	calls := strings.Split(strings.TrimSpace(fr.calls()), "\n")
	var bis []string
	for _, c := range calls {
		if strings.Contains(c, "bisync") {
			bis = append(bis, c)
		}
	}
	if len(bis) < 2 || strings.Contains(bis[0], "--resync") || !strings.Contains(bis[1], "--resync") {
		t.Fatalf("want a plain sync then a merge: %v", bis)
	}
	if b, _ := os.ReadFile(e.cfg.filtersPath(f)); string(b) != filtersText(e.cfg, f) {
		t.Errorf("new filters not written: %q", b)
	}
	if exists(e.cfg.statePath(f, ".filters-upgraded")) || exists(e.cfg.statePath(f, ".auto-merge")) {
		t.Error("markers left behind")
	}
	// Unchanged filters: a plain sync only.
	fr.reset()
	e.syncFolder(f, modeNormal)
	if strings.Contains(fr.calls(), "--resync") {
		t.Errorf("merged without a change: %s", fr.calls())
	}
}
