//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFailedOldFilterFlushLeavesHistoryInPlace(t *testing.T) {
	e, fr, f := syncRig(t, false)
	oldFilters := strings.TrimPrefix(filtersText(e.cfg, f), backupFilter+"\n") + backupFilter + "\n"
	if err := os.WriteFile(e.cfg.filtersPath(f), []byte(oldFilters), 0o600); err != nil {
		t.Fatal(err)
	}
	fr.bisync("ERROR : failed to list the remote: 502 Bad Gateway", 1)
	if e.syncFolder(f, modeNormal) {
		t.Fatal("expected the old-filter flush to fail")
	}
	if b, err := os.ReadFile(e.cfg.filtersPath(f)); err != nil || string(b) != oldFilters {
		t.Fatalf("old filters were lost: %q (%v)", b, err)
	}
	calls := fr.calls()
	if strings.Count(calls, "bisync ") != 1 || strings.Contains(calls, "--resync") ||
		!strings.Contains(calls, "--max-delete 25") || !strings.Contains(calls, "--color NEVER") ||
		exists(e.cfg.statePath(f, ".filters-upgraded")) {
		t.Fatalf("expected a single guarded old-filter sync, got %s", calls)
	}
}

func TestRemoteListingMustConfirmContentsBeforeAllowingDeletion(t *testing.T) {
	for _, tc := range []struct {
		name, listing, wantDetail string
		wantState                 string
	}{
		{"present", "echo keep.txt", "in OpenCloud", StBigDeletion},
		{"empty", "exit 0", missingRemoteText, StFailed},
		{"missing", "echo 'error listing: directory not found' >&2; exit 3", missingRemoteText, StFailed},
		{"bad gateway", "echo partial-output; echo '502 Bad Gateway' >&2; exit 1", remoteUncheckedText, StFailed},
		{"timeout", "echo 'i/o timeout' >&2; exit 1", remoteUncheckedText, StFailed},
		{"failed stderr", "echo partial-output; echo '502 Bad Gateway' >&2", remoteUncheckedText, StFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fr, f := syncRig(t, false)
			writeFile(t, filepath.Join(e.cfg.Local(f), "a.txt"), "a", time.Now())
			script := `#!/bin/sh
case "$1" in
  lsf) ` + tc.listing + ` ;;
  bisync) echo "ERROR : Safety abort: too many deletes on Path2"; exit 1 ;;
esac
`
			if err := os.WriteFile(fr.path(), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			e.syncFolder(f, modeNormal)
			s := state(e, f)
			if s.State != tc.wantState || s.Detail != tc.wantDetail {
				t.Fatalf("listing result: %+v, want %s with %q", s, tc.wantState, tc.wantDetail)
			}
			if tc.wantState == StFailed {
				if _, err := e.AllowBigDeletion(f.Key(), "in OpenCloud", s.BlockGen); err == nil {
					t.Fatal("a listing error allowed a deletion override")
				}
			}
		})
	}
}

func TestRepairListsBothSidesConcurrentlyWithConfiguredCheckers(t *testing.T) {
	e, fr, f := pendingRig(t, twoFiles)
	e.cfg.Checkers = 11
	script := `#!/bin/sh
echo "$*" >> "` + fr.dir + `/calls"
for last; do :; done
case "$last" in
  /*) side=local; other=remote ;;
  *) side=remote; other=local ;;
esac
touch "` + fr.dir + `/$side"
n=0
until [ -f "` + fr.dir + `/$other" ]; do
  [ "$n" -ge 100 ] && exit 1
  n=$((n + 1))
  sleep 0.01
done
cat "` + fr.dir + `/lsjson.$side"
`
	if err := os.WriteFile(fr.path(), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	fr.sides(lsjsonOf("a.txt"), lsjsonOf("a.txt", "gone.txt"))
	p, err := e.CheckDeletions(f.Key())
	if err != nil || len(p.Local) != 1 || p.Local[0] != "gone.txt" {
		t.Fatalf("pending deletions = %+v (%v)", p, err)
	}
	if calls := fr.calls(); strings.Count(calls, "--checkers 11 --color NEVER") != 2 {
		t.Fatalf("listing argv: %s", calls)
	}
}

func TestUnsyncedCountTreatsEmptyListingAsZero(t *testing.T) {
	e, fr, f := syncRig(t, false)
	if err := os.WriteFile(e.cfg.filtersPath(f), []byte(filtersText(e.cfg, f)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fr.path(), []byte(`#!/bin/sh
case "$*" in
  *--filters-file*) exit 2 ;;
  *--filter-from*) exit 0 ;;
  *) printf 'one.txt\n' ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := e.UnsyncedCount(f.Key()); got != 1 {
		t.Fatalf("unsynced count = %d, want 1 when only the unfiltered listing has a file", got)
	}
}

func TestUnkeepRetainsLocalStateWhenConfigCannotBeSaved(t *testing.T) {
	e, fr, f := syncRig(t, false)
	// Make the on-disk config unreadable to the config editor while the engine
	// still has its last valid settings.
	if err := os.WriteFile(configFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.cfg.workPath(f), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.cfg.Local(f), "a.txt"), "a", time.Now())
	fr.bisync("", 0)
	done := make(chan error, 1)
	if _, err := e.Unkeep(f.Key(), func(err error) { done <- err }); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("Unkeep accepted a failed config edit")
	}
	if !exists(e.cfg.statePath(f, ".initialised")) || !exists(e.cfg.workPath(f)) || !exists(filepath.Join(e.cfg.Local(f), "a.txt")) {
		t.Fatal("Unkeep removed state or local files despite failing to save the config")
	}
}

func TestRunCommandInactivityAndHardCap(t *testing.T) {
	e := &Engine{}
	defer e.Shutdown()
	const idle, hard = 150 * time.Millisecond, 650 * time.Millisecond
	run := func(progress <-chan struct{}, seconds string) error {
		_, err := e.runCommand(Config{}, hard, idle, progress, nil, "/bin/sleep", seconds)
		return err
	}
	start := time.Now()
	if err := run(nil, "2"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) >= hard {
		t.Fatalf("silent command should hit the inactivity limit: %v (%s)", err, time.Since(start))
	}
	progress := make(chan struct{}, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(15 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				select {
				case progress <- struct{}{}:
				default:
				}
			}
		}
	}()
	if err := run(progress, "0.30"); err != nil {
		t.Fatalf("activity should keep the command alive beyond the idle limit: %v", err)
	}
	start = time.Now()
	if err := run(progress, "2"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) < hard {
		t.Fatalf("activity should not extend the hard cap: %v (%s)", err, time.Since(start))
	}
}

func TestShutdownKillsAndReapsAChildThatIgnoresInterrupt(t *testing.T) {
	e := &Engine{}
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command("/bin/sh", "-c", `trap '' INT; touch "$1"; exec sleep 30`, "test", ready)
	reaped, err := e.startCommand(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitFor(t, func() bool { return exists(ready) })
	grace := 80 * time.Millisecond
	start := time.Now()
	e.shutdown(grace)
	if time.Since(start) < grace {
		t.Fatal("shutdown skipped the graceful shutdown period")
	}
	if err := <-reaped; err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("unresponsive child exit: %v", err)
	}
	if _, err := e.startCommand(exec.Command("/bin/true")); !errors.Is(err, context.Canceled) {
		t.Fatalf("new command was accepted after shutdown: %v", err)
	}
}
