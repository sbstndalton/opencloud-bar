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

// 2.8: a Repair after signing in to another server must not read the old server's history: what
// the new one doesn't have looks deleted there, and "keep them deleted" would move it away here.
func TestRepairCheckRefusesAnotherServersHistory(t *testing.T) {
	e, fr, f := pendingRig(t, twoFiles)
	fr.sides(lsjsonOf("a.txt", "gone.txt"), lsjsonOf("a.txt")) // the new server has only a.txt
	_ = os.WriteFile(filepath.Join(e.cfg.workPath(f), "server.txt"), []byte("another server"), 0o600)
	if res := e.repairCheck("Docs"); res.Checked || res.Count != 0 || !strings.Contains(res.Error, "another server") {
		t.Fatalf("offered to keep files deleted that were never on this server: %+v", res)
	}
	// The same server, but the folder was moved on this computer.
	_ = os.WriteFile(filepath.Join(e.cfg.workPath(f), "server.txt"), []byte(e.cfg.ServerIdentityFor(f)), 0o600)
	_ = os.WriteFile(filepath.Join(e.cfg.workPath(f), localPathFile), []byte("/somewhere/else"), 0o600)
	if res := e.repairCheck("Docs"); res.Checked || !strings.Contains(res.Error, "another folder") {
		t.Fatalf("history of another local folder: %+v", res)
	}
	_ = os.WriteFile(filepath.Join(e.cfg.workPath(f), localPathFile), []byte(e.cfg.Local(f)), 0o600)
	if res := e.repairCheck("Docs"); !res.Checked || res.Count != 1 {
		t.Fatalf("its own history: %+v", res)
	}
}

// A Repair that can't finish leaves the folder waiting for Repair. Before, the mark was gone
// and the next plain sync could merge by itself, bringing back what the user kept deleted.
func TestUnfinishedRepairStaysMarked(t *testing.T) {
	for _, out := range []string{"ERROR : couldn't list files: connection reset", "NOTICE: Signal received: interrupt", "ERROR : something odd"} {
		e, fr, f := pendingRig(t, twoFiles)
		fr.sides(lsjsonOf("a.txt"), lsjsonOf("a.txt", "gone.txt"))
		const why = "“a.txt” keeps changing on both sides; choose Repair"
		_ = os.WriteFile(e.cfg.statePath(f, ".needs-repair"), []byte(why), 0o600)
		if res := e.repairCheck("Docs"); res.Count != 1 {
			t.Fatalf("check: %+v", res)
		}
		_ = os.WriteFile(filepath.Join(fr.dir, "lsjson.local"), []byte("not json"), 0o600)
		fr.bisync(out, 1)
		for _, keep := range []bool{true, false} {
			if _, err := e.RepairKeeping("Docs", keep); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return !e.Status().Syncing })
			if s := state(e, f); s.State != StNeedsRepair || !exists(e.cfg.statePath(f, ".needs-repair")) {
				t.Fatalf("%s, keep=%v: the folder no longer waits for Repair: %+v", out, keep, s)
			}
		}
		if m := e.Status().Message; !strings.Contains(m, "Couldn't finish repairing") {
			t.Errorf("message %q", m)
		}
		// A repair that works clears the mark and the daily limit.
		fr.bisync("", 0)
		_ = os.WriteFile(e.cfg.statePath(f, ".auto-merge"), []byte(time.Now().Format(time.RFC3339)), 0o600)
		if _, err := e.Repair("Docs"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return !e.Status().Syncing })
		if s := state(e, f); s.State != StOK || exists(e.cfg.statePath(f, ".needs-repair")) || exists(e.cfg.statePath(f, ".auto-merge")) {
			t.Fatalf("after a good repair: %+v", s)
		}
	}
}

// The file names in a run's output don't decide how it ended.
func TestFileNamesDontDecideTheOutcome(t *testing.T) {
	end := "\nERROR : x.bin: Failed to copy: 502 Bad Gateway\nERROR : Bisync aborted. Error is retryable without --resync due to --resilient mode.\nNOTICE: Failed to bisync: 502 Bad Gateway"
	for _, name := range []string{"why paths are out of sync, run --resync.txt", "Safety abort: notes.md", "filters file has changed.txt",
		"Bisync interrupted.txt", "context canceled.log", "Must run --resync.md", "Attempting to gracefully shutdown.txt"} {
		out := "2026/12/30 10:00:00 INFO  : " + name + ": Copied (new)\n2026/12/30 10:00:00 INFO  : - Path1    File is new               - " + name + end
		if r := classifyBisync(out, false); r.outcome != outcomeFailed {
			t.Errorf("%q: outcome %d side %q", name, r.outcome, r.side)
		}
	}
	if r := classifyBisync("ERROR : all files were out of sync/too many deletes.txt: Failed to copy: 500"+end, false); r.outcome != outcomeFailed {
		t.Errorf("a failed file: outcome %d", r.outcome)
	}
	if r := classifyBisync("2026/12/30 10:00:00 INFO  : Signal received: interrupt\nNOTICE: Failed to bisync: x", false); r.outcome != outcomeInterrupted {
		t.Errorf("a signal: outcome %d", r.outcome)
	}
}

// The server check (the tunnel's memory check) doesn't hide a warning, and a change live sync
// saw isn't lost.
func TestServerBusyKeepsWarningsAndChanges(t *testing.T) {
	e, _, f := syncRig(t, false)
	for _, st := range []string{StNeedsRepair, StBigDeletion, StSyncing} {
		e.mu.Lock()
		e.status[f.Key()].State, e.status[f.Key()].Detail = st, "why"
		e.mu.Unlock()
		e.skipFolders([]KeptFolder{f}, "server busy", false)
		if s := state(e, f); s.State != st || s.Detail != "why" {
			t.Errorf("%s was replaced: %+v", st, s)
		}
	}
	e.mu.Lock()
	e.status[f.Key()].State = StOK
	l := e.live()
	l.folder(f.Key())
	l.triggered[f.Key()] = "local change"
	e.mu.Unlock()
	e.skipFolders([]KeptFolder{f}, "server busy", true)
	e.mu.Lock()
	lf := l.folders[f.Key()]
	pending, local, waits := lf.pending, lf.local, !lf.lastLive.IsZero()
	e.mu.Unlock()
	if s := state(e, f); s.State != StSkipped || !pending || !local || !waits || !s.Pending {
		t.Errorf("the change was dropped: %+v pending=%v local=%v waits=%v", s, pending, local, waits)
	}
}

// A change live sync queued just before a pause syncs on resume, even when the timer wouldn't
// come back to the folder for hours.
func TestPauseKeepsQueuedChanges(t *testing.T) {
	e, fr, f := syncRig(t, false)
	e.mu.Lock()
	e.runTimes[f.Key()] = runTimes{start: time.Now(), dur: 2 * time.Hour} // paced: the timer waits hours
	e.work = []workItem{{key: f.Key(), prio: true}}
	e.cfg.Paused = true
	if _, ok := e.pickLocked(); ok {
		t.Error("picked while paused")
	}
	e.cfg.Paused = false
	e.mu.Unlock()
	if strings.Contains(fr.calls(), "bisync") {
		t.Fatal("synced while paused")
	}
	e.tick()
	waitFor(t, func() bool { return strings.Contains(fr.calls(), "bisync") })
	waitFor(t, func() bool { return !e.Status().Syncing })
}

// A stuck transfer is a stuck transfer although bisync renews its lock file.
func TestLockRenewalIsNotProgress(t *testing.T) {
	ch := make(chan struct{}, 1)
	s := &statsFilter{progress: ch}
	_, _ = s.Write([]byte("2026/12/30 18:53:05 INFO  : lock file renewed for 2m0s. New expiration: 2026-12-30 19:03:05 +0000 UTC m=+600.05\n"))
	if len(ch) != 0 {
		t.Fatal("renewing the lock counted as progress: a stuck sync would never be stopped")
	}
	_, _ = s.Write([]byte("2026/12/30 18:53:05 INFO  : a.txt: Copied (new)\n"))
	if len(ch) != 1 {
		t.Fatal("a copied file is progress")
	}
}

// Stop Current Sync interrupts a sync once; the folder carries on with a later sync.
func TestStopSyncInterruptsOnce(t *testing.T) {
	e, fr, f := syncRig(t, false)
	script := `#!/bin/sh
d="` + fr.dir + `"
trap 'echo int >> "$d/ints"' INT
echo started >> "$d/calls"
n=0; while [ $n -lt 40 ] && [ ! -f "$d/ints" ]; do sleep 0.05; n=$((n+1)); done
sleep 0.3
echo "INFO  : Signal received: interrupt"
exit 1
`
	if err := os.WriteFile(fr.path(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if e.StopSync() {
		t.Fatal("nothing was running")
	}
	if err := e.SyncFolder(f.Key()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(fr.calls(), "started") })
	if !e.StopSync() {
		t.Fatal("nothing stopped")
	}
	e.StopSync() // a second click must not reach rclone: it would skip saving its state
	waitFor(t, func() bool { return !e.Status().Syncing })
	b, _ := os.ReadFile(filepath.Join(fr.dir, "ints"))
	if n := strings.Count(string(b), "int"); n != 1 {
		t.Errorf("%d interrupts, want 1", n)
	}
	if s := state(e, f); s.State != StSkipped || e.Status().Message == stoppingText {
		t.Errorf("after stopping: %+v, message %q", s, e.Status().Message)
	}
}

// Keep This Version: if the copy can't take the name, the current file is still there.
func TestKeepVersionFailureLosesNothing(t *testing.T) {
	local, st := t.TempDir(), t.TempDir()
	// The "file" the copy should replace is a folder with something in it: the rename fails.
	loser := filepath.Join(local, "a.txt.conflict1")
	winner := filepath.Join(local, "a.txt")
	writeFile(t, winner, "current", time.Now())
	if err := os.Mkdir(loser, 0o700); err != nil { // renaming a folder over a file fails everywhere
		t.Fatal(err)
	}
	err := keepConflictVersion(local, st, "docs-1", "a.txt.conflict1", []Conflict{{File: "a.txt.conflict1", Original: "a.txt"}}, time.Now())
	if err == nil {
		t.Fatal("expected a failure")
	}
	if b, rerr := os.ReadFile(winner); rerr != nil || string(b) != "current" {
		t.Fatalf("the current file is gone after a failed Keep This Version (%v): the next sync would delete it in OpenCloud", rerr)
	}
}

func realRclone(t *testing.T) string {
	t.Helper()
	rc, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not installed")
	}
	return rc
}

// realRig: an engine on real rclone, with a plain folder standing in for OpenCloud.
func realRig(t *testing.T) (e *Engine, f KeptFolder, local, remote string) {
	t.Helper()
	rc := realRclone(t)
	e, _, f = syncRig(t, true)
	remoteRoot := t.TempDir()
	// The remote's name is an alias of remoteRoot; the app adds ",url='…'" to it, which alias ignores.
	wrapper := filepath.Join(t.TempDir(), "rclone")
	conf := filepath.Join(filepath.Dir(wrapper), "rclone.conf")
	_ = os.WriteFile(conf, nil, 0o600)
	script := `#!/usr/bin/env python3
import os,re,sys
args=[re.sub(r"^:?[a-z]+,[^:]*url='[^']*':", "` + remoteRoot + `/", a) for a in sys.argv[1:]]
os.execv("` + rc + `", ["rclone","--config","` + conf + `"]+args)
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	e.cfg.RclonePath = wrapper
	remote = filepath.Join(remoteRoot, "Docs")
	if err := os.MkdirAll(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	return e, f, e.cfg.Local(f), remote
}

// Real rclone: a folder that was empty when it was kept syncs once something is in it. Before,
// bisync refused it for good ("empty prior Path1 listing").
func TestFolderKeptEmptySyncsLater(t *testing.T) {
	e, f, local, remote := realRig(t)
	for i := 0; i < 2; i++ { // still empty: fine, and nothing in Recent Changes each time
		if !e.syncFolder(f, modeNormal) {
			t.Fatalf("empty sync %d: %+v", i, state(e, f))
		}
	}
	if n := len(e.RecentChanges(0)); n > 1 {
		t.Errorf("%d Recent Changes lines for an empty folder", n)
	}
	writeFile(t, filepath.Join(local, "new.txt"), "x", time.Now())
	if !e.syncFolder(f, modeNormal) {
		t.Fatalf("a file put into an empty kept folder never syncs: %+v", state(e, f))
	}
	if !exists(filepath.Join(remote, "new.txt")) {
		t.Fatal("not uploaded")
	}
	// Everything deleted here: said as what it is, not "rclone failed".
	_ = os.Remove(filepath.Join(local, "new.txt"))
	if e.syncFolder(f, modeNormal) {
		t.Fatal("an emptied folder was applied to OpenCloud")
	}
	if s := state(e, f); s.Detail != missingLocalText("Docs") {
		t.Errorf("emptied folder: %+v", s)
	}
	if !exists(filepath.Join(remote, "new.txt")) {
		t.Fatal("the file in OpenCloud is gone")
	}
}

// Changed excludes on a folder that is still empty.
func TestFiltersChangeOnEmptyFolder(t *testing.T) {
	e, f, _, _ := realRig(t)
	if !e.syncFolder(f, modeNormal) {
		t.Fatal("first sync")
	}
	e.cfg.CommonFilters = append(e.cfg.CommonFilters, "- *.iso")
	if !e.syncFolder(f, modeNormal) {
		t.Fatalf("empty folder after an excludes change: %+v", state(e, f))
	}
}

// Real rclone, many rounds of changes on both sides: both ends always hold the same files, and
// no content is ever lost (a copy that lost a conflict or a merge is still somewhere).
func TestRealSyncRoundsKeepBothSidesEqual(t *testing.T) {
	e, f, local, remote := realRig(t)
	when := time.Now().Add(-time.Hour).Truncate(time.Second)
	next := func() time.Time { when = when.Add(10 * time.Second); return when }
	for i := 0; i < 20; i++ {
		writeFile(t, filepath.Join(local, "d", fmt.Sprintf("f%02d ü%%20.txt", i)), fmt.Sprint(i), next())
	}
	same := func(step string) {
		t.Helper()
		out, err := exec.Command("diff", "-r", local, remote).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: the two sides differ:\n%s", step, out)
		}
	}
	run := func(step string) {
		t.Helper()
		if !e.syncFolder(f, modeNormal) {
			t.Fatalf("%s: %+v", step, state(e, f))
		}
		same(step)
	}
	run("first sync")
	_ = os.Remove(filepath.Join(local, "d", "f00 ü%20.txt"))
	_ = os.Remove(filepath.Join(remote, "d", "f01 ü%20.txt"))
	writeFile(t, filepath.Join(local, "d", "f02 ü%20.txt"), "newer here", next())
	writeFile(t, filepath.Join(remote, "why paths are out of sync, run --resync.txt"), "r", next())
	run("changes on both sides")
	if exists(filepath.Join(remote, "d", "f00 ü%20.txt")) || exists(filepath.Join(local, "d", "f01 ü%20.txt")) {
		t.Fatal("a deletion didn't reach the other side")
	}
	// The same file changed on both sides: the newer wins, the other is kept next to it.
	writeFile(t, filepath.Join(local, "d", "f03 ü%20.txt"), "older edit", next())
	writeFile(t, filepath.Join(remote, "d", "f03 ü%20.txt"), "the newer edit", next())
	run("conflict")
	if c := state(e, f).Conflicts; len(c) != 1 || c[0].Original != "d/f03 ü%20.txt" {
		t.Fatalf("conflicts: %+v", c)
	}
	// Repair, keeping a deletion made since the last sync, after an attempt that failed.
	_ = os.Remove(filepath.Join(local, "d", "f04 ü%20.txt"))
	e.markNeedsRepair(f, "sync history is out of date")
	res := e.repairCheck("Docs")
	if !res.Checked || res.Count != 1 {
		t.Fatalf("repair check: %+v", res)
	}
	good := e.cfg.RclonePath
	e.mu.Lock()
	e.cfg.RclonePath = "/nonexistent/rclone"
	e.mu.Unlock()
	if _, err := e.RepairKeeping("Docs", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !e.Status().Syncing })
	e.mu.Lock()
	e.cfg.RclonePath = good
	e.mu.Unlock()
	if e.runItem(f, workItem{key: f.Key()}, ""); exists(filepath.Join(local, "d", "f04 ü%20.txt")) {
		t.Fatal("the deletion came back on its own after a failed Repair")
	}
	if res = e.repairCheck("Docs"); res.Count != 1 {
		t.Fatalf("second check: %+v", res)
	}
	if _, err := e.RepairKeeping("Docs", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !e.Status().Syncing })
	if s := state(e, f); s.State != StOK {
		t.Fatalf("repair: %+v", s)
	}
	same("repair")
	if exists(filepath.Join(remote, "d", "f04 ü%20.txt")) {
		t.Fatal("Repair brought the deleted file back")
	}
	kept := 0
	_ = filepath.WalkDir(filepath.Dir(remote), func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.Contains(p, "-deleted") && strings.HasSuffix(p, "f04 ü%20.txt") {
			kept++
		}
		return nil
	})
	if kept != 1 {
		t.Errorf("%d backup copies of the deleted file, want 1", kept)
	}
}
