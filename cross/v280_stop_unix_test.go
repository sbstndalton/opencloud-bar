//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Syncs that are cut off (Stop Current Sync, Quit, a crash) with real rclone: the folder always
// goes on by itself or asks for Repair, and nothing deleted comes back.

func manyFiles(t *testing.T, dir string, n, size int) {
	t.Helper()
	for i := 0; i < n; i++ {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("f%03d.bin", i)), strings.Repeat("x", size)+fmt.Sprint(i), time.Now().Add(-time.Hour).Truncate(time.Second))
	}
}

func filesIn(dir string) (n int) {
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// asWindows: an interrupt ends rclone at once, as on Windows.
func asWindows(t *testing.T) {
	t.Helper()
	interruptChild = func(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
	t.Cleanup(func() { interruptChild = interrupt })
}

// stopDuring syncs f slowly and stops it once a file has begun to arrive in dir.
func stopDuring(t *testing.T, e *Engine, f KeptFolder, dir string) {
	t.Helper()
	e.mu.Lock()
	e.cfg.BwLimitUp, e.cfg.BwLimitDown = "300K", "300K"
	e.mu.Unlock()
	before := filesIn(dir)
	if err := e.SyncFolder(f.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return filesIn(dir) > before })
	if !e.StopSync() {
		t.Fatal("nothing to stop")
	}
	waitFor(t, func() bool { return !e.Status().Syncing })
	if s := state(e, f); s.State != StSkipped {
		t.Errorf("a stopped sync shows %q %q", s.State, s.Detail)
	}
	if l, _ := filepath.Glob(filepath.Join(e.cfg.workPath(f), "*.lck")); len(l) != 0 {
		t.Errorf("its lock is left: %v", l)
	}
	e.mu.Lock()
	e.cfg.BwLimitUp, e.cfg.BwLimitDown = "", ""
	e.mu.Unlock()
}

func eachStop(t *testing.T, test func(t *testing.T)) {
	t.Run("linux", test)
	t.Run("windows", func(t *testing.T) { asWindows(t); test(t) })
}

func TestStoppedFirstUploadGoesOn(t *testing.T) {
	eachStop(t, func(t *testing.T) {
		e, f, local, remote := realRig(t)
		e.syncFolder(f, modeNormal) // kept empty
		manyFiles(t, local, 40, 50000)
		stopDuring(t, e, f, remote)
		if !e.syncFolder(f, modeNormal) || filesIn(remote) != 40 {
			t.Errorf("%+v, %d of 40 in OpenCloud", state(e, f), filesIn(remote))
		}
	})
}

func TestStoppedSecondSyncGoesOn(t *testing.T) {
	eachStop(t, func(t *testing.T) {
		e, f, local, remote := realRig(t)
		manyFiles(t, local, 50, 100)
		e.syncFolder(f, modeNormal)
		_ = os.Remove(filepath.Join(local, "f007.bin"))
		manyFiles(t, filepath.Join(local, "new"), 40, 50000)
		stopDuring(t, e, f, remote)
		ok := e.syncFolder(f, modeNormal)
		if s := state(e, f); !ok || filesIn(remote) != 89 {
			t.Errorf("%d files in OpenCloud, want 89: %+v", filesIn(remote), s)
		}
		if exists(filepath.Join(local, "f007.bin")) {
			t.Error("a deleted file came back")
		}
	})
}

// A download that was cut off leaves nothing behind that syncs as a file.
func TestCutOffDownloadLeavesNothing(t *testing.T) {
	eachStop(t, func(t *testing.T) {
		e, f, local, remote := realRig(t)
		writeFile(t, filepath.Join(local, "mine.12345678.partial"), "not rclone's", time.Now())
		e.syncFolder(f, modeNormal)
		manyFiles(t, remote, 20, 100000)
		stopDuring(t, e, f, local)
		if !e.syncFolder(f, modeNormal) {
			t.Fatalf("%+v", state(e, f))
		}
		if a, b := filesIn(local), filesIn(remote); a != 21 || b != 21 {
			t.Errorf("%d files here, %d in OpenCloud, want 21", a, b)
		}
	})
}

// The excluded files are not deletions, also when the merge after the change was stopped, and
// when the excludes change once more before it ran again.
func TestStoppedExcludesMerge(t *testing.T) {
	eachStop(t, func(t *testing.T) {
		for _, again := range []bool{false, true} {
			e, f, local, remote := realRig(t)
			base := e.cfg.CommonFilters
			set := func(rules ...string) {
				e.mu.Lock()
				e.cfg.CommonFilters = append(append([]string{}, base...), rules...)
				e.mu.Unlock()
			}
			set("- /big/**")
			manyFiles(t, filepath.Join(local, "a"), 10, 100)
			manyFiles(t, filepath.Join(local, "b"), 10, 100)
			manyFiles(t, filepath.Join(local, "big"), 40, 50000)
			e.syncFolder(f, modeNormal)
			e.syncFolder(f, modeNormal)
			set("- /a/**") // Choose Subfolders: big on, a off
			stopDuring(t, e, f, filepath.Join(remote, "big"))
			if again {
				set("- /a/**", "- /none/**")
			}
			if !e.syncFolder(f, modeNormal) || !e.syncFolder(f, modeNormal) {
				t.Errorf("changed again %v: %+v", again, state(e, f))
			}
			if n := filesIn(remote); n != 60 {
				t.Errorf("%d files in OpenCloud, want 60", n)
			}
		}
	})
}

// Kept empty, filled, then cut off: rclone goes back to its older, empty listing. That must not
// count as "nothing was here": a merge would bring deleted files back.
func TestEmptyOldListingBringsNothingBack(t *testing.T) {
	asWindows(t)
	e, f, local, remote := realRig(t)
	e.syncFolder(f, modeNormal)
	manyFiles(t, local, 20, 100)
	e.syncFolder(f, modeNormal)
	_ = os.Remove(filepath.Join(local, "f003.bin"))
	manyFiles(t, filepath.Join(local, "new"), 40, 50000)
	stopDuring(t, e, f, filepath.Join(remote, "new"))
	_ = os.Remove(filepath.Join(local, "f004.bin"))
	for i := 0; i < 3; i++ {
		e.syncFolder(f, modeNormal)
	}
	if s := state(e, f); s.State != StOK && s.State != StNeedsRepair {
		t.Errorf("stuck: %+v", s)
	}
	if exists(filepath.Join(local, "f003.bin")) || exists(filepath.Join(local, "f004.bin")) {
		t.Errorf("deleted files came back (%+v)", state(e, f))
	}
	if state(e, f).State == StNeedsRepair {
		if c := e.repairCheck("Docs"); c.Checked {
			t.Errorf("Repair claims to know what was deleted: %+v", c)
		}
	}
}

// Everything deleted but an excluded file: never a deletion to allow (rclone would refuse it
// every time), and Stop Keeping works, leaving the files where they are.
func TestEmptiedSideAndStopKeeping(t *testing.T) {
	for _, side := range []string{"here", "in OpenCloud"} {
		t.Run(side, func(t *testing.T) {
			e, f, local, remote := realRig(t)
			manyFiles(t, local, 5, 100)
			e.syncFolder(f, modeNormal)
			dir, want := local, missingLocalText("Docs")
			if side != "here" {
				dir, want = remote, missingRemoteText
			}
			for i := 0; i < 5; i++ {
				_ = os.Remove(filepath.Join(dir, fmt.Sprintf("f%03d.bin", i)))
			}
			writeFile(t, filepath.Join(local, "Thumbs.db"), "x", time.Now())
			e.syncFolder(f, modeNormal)
			if s := state(e, f); s.State != StFailed || s.Detail != want {
				t.Fatalf("%+v", s)
			}
			res := make(chan error, 1)
			if _, err := e.Unkeep("Docs", func(err error) { res <- err }); err != nil {
				t.Fatal(err)
			}
			if err := <-res; err == nil || !strings.Contains(err.Error(), "Stopped keeping") {
				t.Errorf("%v", err)
			}
			if _, kept := e.find("Docs"); kept || !exists(filepath.Join(local, "Thumbs.db")) {
				t.Errorf("still kept %v, copy there %v", kept, exists(local))
			}
		})
	}
}

// Stop drops nothing live sync noted for another folder that waits.
func TestStopKeepsWaitingChanges(t *testing.T) {
	e, fr, f := syncRig(t, false)
	_ = os.WriteFile(fr.path(), []byte("#!/bin/sh\ntrap 'exit 1' INT\nn=0; while [ $n -lt 100 ]; do sleep 0.05; n=$((n+1)); done\n"), 0o700)
	g := KeptFolder{Path: "Other", StateName: "other-1"}
	_ = os.MkdirAll(e.cfg.Local(g), 0o700)
	_ = os.WriteFile(e.cfg.statePath(g, ".initialised"), nil, 0o600)
	e.mu.Lock()
	e.cfg.Kept = append(e.cfg.Kept, g)
	e.cfg.SyncParallel = 1
	e.refreshStatusLocked()
	e.live().folder(g.Key())
	e.mu.Unlock()
	if err := e.SyncFolder(f.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return state(e, f).State == StSyncing })
	if err := e.SyncFolder(g.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.waitingLocked(g.Key()) })
	time.Sleep(100 * time.Millisecond) // the shell sets its trap
	if !e.StopSync() {
		t.Fatal("nothing to stop")
	}
	waitFor(t, func() bool { return !e.Status().Syncing })
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.status[g.Key()].Pending || !e.live().folders[g.Key()].pending {
		t.Error("the waiting change was forgotten")
	}
}

// Saved during a sync: the page shows what was saved, not what still applies.
func TestPageShowsSettingsSavedDuringSync(t *testing.T) {
	r := newUIRig(t)
	r.login()
	r.e.mu.Lock()
	r.e.lanes, r.e.syncing = 1, true
	r.e.mu.Unlock()
	t.Cleanup(func() { reloadRetrying.Store(false) })
	r.post("/ui/api/config", `{"liveSync":false,"syncIntervalSeconds":900}`)
	if c := r.e.uiState()["config"].(map[string]any); c["liveSync"] != false || c["syncIntervalSeconds"] != 900 {
		t.Errorf("%v %v", c["liveSync"], c["syncIntervalSeconds"])
	}
}

// rclone killed while it wrote its listings: half a listing would make the next sync bring
// deleted files back.
func TestKilledWhileWritingListings(t *testing.T) {
	e, f, local, remote := realRig(t)
	manyFiles(t, local, 40, 10)
	e.syncFolder(f, modeNormal)
	_, p2, _ := findListings(e.cfg.workPath(f))
	interruptChild = func(cmd *exec.Cmd) {
		_ = cmd.Process.Kill()
		b, _ := os.ReadFile(p2)
		_ = os.WriteFile(p2, b[:len(b)/2], 0o600)
	}
	t.Cleanup(func() { interruptChild = interrupt })
	manyFiles(t, filepath.Join(local, "new"), 40, 50000)
	stopDuring(t, e, f, remote)
	_ = os.Remove(filepath.Join(local, "f038.bin"))
	_ = os.Remove(filepath.Join(remote, "f039.bin"))
	_ = removePartials(remote) // a server keeps no half uploads
	if !e.syncFolder(f, modeNormal) {
		t.Errorf("%+v", state(e, f))
	}
	if a, b := filesIn(local), filesIn(remote); a != 78 || b != 78 {
		t.Errorf("%d files here, %d in OpenCloud, want 78", a, b)
	}
}

// A folder parked for changed excludes merges by itself; stopped in the middle, it goes on.
func TestStoppedExcludesRecovery(t *testing.T) {
	e, f, local, remote := realRig(t)
	base := e.cfg.CommonFilters
	e.cfg.CommonFilters = append(append([]string{}, base...), "- /big/**")
	manyFiles(t, filepath.Join(local, "a"), 20, 100)
	manyFiles(t, filepath.Join(local, "big"), 40, 50000)
	e.syncFolder(f, modeNormal)
	e.cfg.CommonFilters = base
	e.markNeedsRepair(f, "the excludes changed, so the sync history must start over; choose Repair")
	stopDuring(t, e, f, remote)
	if !e.syncFolder(f, modeNormal) || filesIn(remote) != 60 {
		t.Errorf("%+v, %d of 60 files", state(e, f), filesIn(remote))
	}
}
