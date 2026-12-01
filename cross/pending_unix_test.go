//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pendingRig: syncRig whose fake rclone also answers lsjson (lsjson.local for a local path,
// lsjson.remote otherwise), and a folder with listings from its last sync.
func pendingRig(t *testing.T, listing string) (*Engine, *fakeRclone, KeptFolder) {
	t.Helper()
	e, fr, f := syncRig(t, false)
	script := `#!/bin/sh
d="` + fr.dir + `"
echo "$*" >> "$d/calls"
for last; do :; done
case "$1" in
lsf) [ -f "$d/lsf" ] && cat "$d/lsf"; exit 0 ;;
lsjson) case "$last" in /*) cat "$d/lsjson.local" ;; *) cat "$d/lsjson.remote" ;; esac; exit 0 ;;
bisync) [ -f "$d/bisync.out" ] && cat "$d/bisync.out"; [ -f "$d/bisync.code" ] && exit "$(cat "$d/bisync.code")"; exit 0 ;;
esac
exit 0
`
	if err := os.WriteFile(fr.path(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	work := e.cfg.workPath(f)
	_ = os.MkdirAll(work, 0o700)
	head := "# bisync listing v1 from 2026-12-01T10:00:00.000000000+0000\n"
	_ = os.WriteFile(filepath.Join(work, "x..y.path1.lst"), []byte(head+listing), 0o600)
	_ = os.WriteFile(filepath.Join(work, "x..y.path2.lst"), []byte(head+listing), 0o600)
	_ = os.WriteFile(filepath.Join(work, "server.txt"), []byte(e.cfg.ServerIdentityFor(f)), 0o600)
	_ = os.WriteFile(filepath.Join(e.cfg.Local(f), "a.txt"), []byte("a"), 0o600)
	fr.lsf("a.txt\n")
	return e, fr, f
}

const twoFiles = `-        1 - - 2026-12-01T10:00:00.000000000+0000 "a.txt"
-        4 - - 2026-12-01T10:00:00.000000000+0000 "gone.txt"
`

func lsjsonOf(names ...string) string {
	var parts []string
	for _, n := range names {
		size := "1"
		if n == "gone.txt" {
			size = "4"
		}
		parts = append(parts, `{"Path":"`+n+`","Name":"`+n+`","Size":`+size+`,"ModTime":"2026-12-01T10:00:00Z","IsDir":false}`)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func (r *fakeRclone) sides(local, remote string) {
	_ = os.WriteFile(filepath.Join(r.dir, "lsjson.local"), []byte(local), 0o600)
	_ = os.WriteFile(filepath.Join(r.dir, "lsjson.remote"), []byte(remote), 0o600)
}

const exclReason = "the excludes changed, so the sync history must start over; choose Repair"

// A folder parked because its excludes changed merges by itself when nothing deleted would
// come back.
func TestExcludesParkRecoversWithoutDeletions(t *testing.T) {
	e, fr, f := pendingRig(t, twoFiles)
	fr.sides(lsjsonOf("a.txt", "gone.txt"), lsjsonOf("a.txt", "gone.txt"))
	_ = os.WriteFile(e.cfg.statePath(f, ".needs-repair"), []byte(exclReason), 0o600)
	e.runItem(f, workItem{key: f.Key()}, "")
	if !strings.Contains(fr.calls(), "--resync") {
		t.Fatalf("no merge: %s", fr.calls())
	}
	if exists(e.cfg.statePath(f, ".needs-repair")) || state(e, f).State != StOK {
		t.Fatalf("still parked: %+v", state(e, f))
	}
	if b, _ := os.ReadFile(e.cfg.filtersPath(f)); string(b) != filtersText(e.cfg, f) {
		t.Errorf("filters not current: %q", b)
	}
}

// With a deletion waiting it keeps waiting for Repair, and isn't checked again every interval.
func TestExcludesParkWaitsWhenDeletionsPending(t *testing.T) {
	e, fr, f := pendingRig(t, twoFiles)
	fr.sides(lsjsonOf("a.txt"), lsjsonOf("a.txt", "gone.txt")) // gone.txt deleted here
	_ = os.WriteFile(e.cfg.statePath(f, ".needs-repair"), []byte(exclReason), 0o600)
	e.runItem(f, workItem{key: f.Key()}, "")
	if strings.Contains(fr.calls(), "bisync") {
		t.Fatalf("merged with a deletion pending: %s", fr.calls())
	}
	if s := state(e, f); s.State != StNeedsRepair || s.Detail != exclReason || !exists(e.cfg.statePath(f, ".needs-repair")) {
		t.Fatalf("not parked: %+v", s)
	}
	fr.reset()
	e.runItem(f, workItem{key: f.Key()}, "")
	if fr.calls() != "" {
		t.Errorf("checked again for the same park: %s", fr.calls())
	}
	// Another reason is left alone.
	_ = os.WriteFile(e.cfg.statePath(f, ".needs-repair"), []byte("sync history is out of date"), 0o600)
	e.runItem(f, workItem{key: f.Key()}, "")
	if fr.calls() != "" {
		t.Errorf("another reason was checked: %s", fr.calls())
	}
	// No listings: can't tell, so it waits.
	e2, fr2, f2 := pendingRig(t, twoFiles)
	_ = os.RemoveAll(e2.cfg.workPath(f2))
	_ = os.MkdirAll(e2.cfg.workPath(f2), 0o700)
	_ = os.WriteFile(filepath.Join(e2.cfg.workPath(f2), "server.txt"), []byte(e2.cfg.ServerIdentityFor(f2)), 0o600)
	_ = os.WriteFile(e2.cfg.statePath(f2, ".needs-repair"), []byte(exclReason), 0o600)
	e2.runItem(f2, workItem{key: f2.Key()}, "")
	if strings.Contains(fr2.calls(), "bisync") || state(e2, f2).State != StNeedsRepair {
		t.Errorf("merged without listings: %s %+v", fr2.calls(), state(e2, f2))
	}
}

// Repair that keeps deletions moves the deleted file's other copy to the backups before the merge.
func TestRepairKeepsDeletions(t *testing.T) {
	e, fr, f := pendingRig(t, twoFiles)
	fr.sides(lsjsonOf("a.txt"), lsjsonOf("a.txt", "gone.txt"))
	res := e.repairCheck("Docs")
	if !res.Checked || res.Count != 1 || !strings.Contains(res.Text, "1 file deleted on this computer") {
		t.Fatalf("check: %+v", res)
	}
	if exists(e.cfg.filtersPath(f)) {
		t.Error("the check wrote the folder's filters file")
	}
	fr.reset()
	e.repairKeep = map[string]bool{f.Key(): true}
	if !e.syncFolder(f, modeRepair) {
		t.Fatalf("repair failed: %+v", state(e, f))
	}
	calls := fr.calls()
	mv, rs := strings.Index(calls, "move "), strings.Index(calls, "--resync")
	if mv < 0 || rs < 0 || mv > rs {
		t.Fatalf("want the move before the merge: %s", calls)
	}
	line := calls[mv:]
	line = line[:strings.Index(line, "\n")]
	if !strings.Contains(line, "--files-from-raw") || !strings.Contains(line, backupFolderName+"/docs-1/") || !strings.Contains(line, "-deleted") {
		t.Errorf("move: %s", line)
	}

	// Without a check to go by, nothing is merged.
	fr.reset()
	e.repairKeep = map[string]bool{f.Key(): true}
	if e.syncFolder(f, modeRepair) || strings.Contains(fr.calls(), "--resync") {
		t.Fatalf("merged without the check: %s", fr.calls())
	}
	if !strings.Contains(state(e, f).Detail, "couldn't keep the deleted files deleted") {
		t.Errorf("state: %+v", state(e, f))
	}

	// Restoring (the default) moves nothing.
	fr.reset()
	if !e.syncFolder(f, modeRepair) || strings.Contains(fr.calls(), "move ") {
		t.Errorf("plain repair: %s", fr.calls())
	}
}
