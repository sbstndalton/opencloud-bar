package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const sampleListing = `# bisync listing v1 from 2026-12-01T14:37:47.667514000+0000
d       -1 - - 2026-12-01T14:37:47.611275989+0000 "empty"
d       -1 - - 2026-12-01T14:37:47.608944116+0000 "sub"
-        2 - - 2026-12-01T14:37:47.608991991+0000 "sub/we\"ird name.txt"
-        3 md5:abc - 2026-12-01T14:37:47.608870658+0000 "x.txt"
-  1234567 - - 2026-12-01T14:37:47.000000000-0500 "ünï/ça va.txt"
`

func TestParseListing(t *testing.T) {
	m, err := parseListing(strings.NewReader(sampleListing))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 5 {
		t.Fatalf("entries: %v", m)
	}
	if e := m[`sub/we"ird name.txt`]; e.Dir || e.Size != 2 {
		t.Errorf("quoted name: %+v", e)
	}
	if !m["sub"].Dir || !m["empty"].Dir {
		t.Error("folders not marked")
	}
	if e := m["ünï/ça va.txt"]; e.Size != 1234567 || e.Mod.UTC().Hour() != 19 {
		t.Errorf("unicode / zone: %+v", e)
	}
	if _, err := parseListing(strings.NewReader("- garbage\n")); err == nil {
		t.Error("an unreadable line must fail the whole listing")
	}
}

func lst(entries ...any) map[string]listEntry {
	m := map[string]listEntry{}
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < len(entries); i += 2 {
		name := entries[i].(string)
		v := entries[i+1].(int)
		if v < 0 {
			m[name] = listEntry{Dir: true, Size: -1, Mod: base}
		} else {
			m[name] = listEntry{Size: int64(v), Mod: base.Add(time.Duration(v) * time.Minute)}
		}
	}
	return m
}

func TestComparePending(t *testing.T) {
	last := lst("a.txt", 1, "b.txt", 2, "c.txt", 3, "d.txt", 4, "old", -1, "old/x", 5, "old/in", -1, "old/in/y", 6, "keep.txt", 9)
	// This computer: a.txt and old/ deleted; c.txt deleted here and edited in OpenCloud.
	now1 := lst("b.txt", 2, "d.txt", 4, "keep.txt", 9)
	// OpenCloud: b.txt deleted; c.txt edited; d.txt deleted on both sides... no: d.txt here only.
	now2 := lst("a.txt", 1, "c.txt", 30, "old", -1, "old/x", 5, "old/in", -1, "old/in/y", 6, "keep.txt", 9)
	p, err := comparePending(last, last, now1, now2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.txt", "old/in/y", "old/x"}; !reflect.DeepEqual(p.Local, want) {
		t.Errorf("deleted here: %v", p.Local)
	}
	if want := []string{"b.txt", "d.txt"}; !reflect.DeepEqual(p.Remote, want) {
		t.Errorf("deleted in OpenCloud: %v", p.Remote)
	}
	if !reflect.DeepEqual(p.LocalDirs, []string{"old"}) || len(p.RemoteDirs) != 0 {
		t.Errorf("folders: %v %v", p.LocalDirs, p.RemoteDirs)
	}
	if p.Changed != 1 || p.Count() != 5 {
		t.Errorf("changed %d count %d", p.Changed, p.Count())
	}
	if !strings.HasPrefix(p.Text(), "5 files deleted since the last good sync will come back (a.txt, b.txt, d.txt, …)") {
		t.Errorf("text: %q", p.Text())
	}
	// A second's difference (WebDAV) is the same file.
	now2b := lst("a.txt", 1, "z", 2)
	e := now2b["a.txt"]
	e.Mod = e.Mod.Add(900 * time.Millisecond)
	now2b["a.txt"] = e
	p, _ = comparePending(lst("a.txt", 1, "z", 2), lst("a.txt", 1, "z", 2), lst("z", 2), now2b)
	if len(p.Local) != 1 || p.Text() != "1 file deleted on this computer since the last good sync will come back (a.txt)" {
		t.Errorf("sub-second: %+v %q", p, p.Text())
	}
	// Nothing deleted: nothing to say.
	p, _ = comparePending(last, last, last, last)
	if p.Count() != 0 || p.Text() != "" || p.Changed != 0 {
		t.Errorf("clean: %+v", p)
	}
	// An emptied side is never read as deletions.
	if _, err := comparePending(last, last, lst("old", -1), last); err == nil {
		t.Error("empty local copy taken for deletions")
	}
	if _, err := comparePending(last, last, last, map[string]listEntry{}); err == nil {
		t.Error("empty OpenCloud copy taken for deletions")
	}
}

func TestApprovedOnly(t *testing.T) {
	now := pendingDeletions{Local: []string{"a", "new"}, Remote: []string{"b"}, LocalDirs: []string{"d"}}
	seen := pendingDeletions{Local: []string{"a"}, Remote: []string{"b", "gone"}}
	got := approvedOnly(now, seen)
	if !reflect.DeepEqual(got.Local, []string{"a"}) || !reflect.DeepEqual(got.Remote, []string{"b"}) || len(got.LocalDirs) != 0 {
		t.Errorf("approved: %+v", got)
	}
}

func TestFindListingsNewest(t *testing.T) {
	d := t.TempDir()
	if _, _, ok := findListings(d); ok {
		t.Fatal("found listings in an empty folder")
	}
	for _, n := range []string{"old..r.path1.lst", "old..r.path2.lst", "new..r.path1.lst", "new..r.path2.lst", "lone..r.path1.lst", "new..r.path1.lst-new"} {
		_ = os.WriteFile(filepath.Join(d, n), nil, 0o600)
	}
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(d, "old..r.path1.lst"), past, past)
	_ = os.Chtimes(filepath.Join(d, "lone..r.path1.lst"), past.Add(2*time.Hour), past.Add(2*time.Hour))
	p1, p2, ok := findListings(d)
	if !ok || filepath.Base(p1) != "new..r.path1.lst" || filepath.Base(p2) != "new..r.path2.lst" {
		t.Errorf("got %q %q %v", p1, p2, ok)
	}
}

func TestExcludesReason(t *testing.T) {
	if !isExcludesReason("the excludes changed, so the sync history must start over; choose Repair") {
		t.Error("2.7.1 reason not recognised")
	}
	if isExcludesReason("sync history is out of date") {
		t.Error("other reason taken for an excludes change")
	}
}

// Real rclone, when installed: its listings parse, and a deletion on one side is found.
func TestPendingWithRealRclone(t *testing.T) {
	rc, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not installed")
	}
	d := t.TempDir()
	a, b, work := filepath.Join(d, "a"), filepath.Join(d, "b"), filepath.Join(d, "work")
	for _, p := range []string{filepath.Join(a, "sub"), b, work} {
		_ = os.MkdirAll(p, 0o700)
	}
	_ = os.WriteFile(filepath.Join(a, "x.txt"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(a, "sub", `we"ird ü.txt`), []byte("yy"), 0o600)
	_ = os.WriteFile(filepath.Join(a, "y.txt"), []byte("y"), 0o600)
	filters := filepath.Join(d, "filters.txt")
	_ = os.WriteFile(filters, []byte("- *.tmp\n"), 0o600)
	if out, err := exec.Command(rc, "bisync", a, b, "--workdir", work, "--resync", "--create-empty-src-dirs", "--filters-file", filters).CombinedOutput(); err != nil {
		t.Skipf("rclone bisync didn't run: %v %s", err, out)
	}
	_ = os.Remove(filepath.Join(a, "x.txt"))                  // deleted here
	_ = os.Remove(filepath.Join(b, "sub", `we"ird ü.txt`))    // deleted in "OpenCloud"
	_ = os.WriteFile(filepath.Join(a, "new.tmp"), nil, 0o600) // excluded, ignored
	cfg := Config{RclonePath: rc}
	p1, p2, ok := findListings(work)
	if !ok {
		t.Fatal("no listings")
	}
	last1, err1 := readListingFile(p1)
	last2, err2 := readListingFile(p2)
	e := &Engine{}
	now1, err3 := e.listNow(context.Background(), cfg, filters, a)
	now2, err4 := e.listNow(context.Background(), cfg, filters, b)
	for _, err := range []error{err1, err2, err3, err4} {
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := comparePending(last1, last2, now1, now2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Local, []string{"x.txt"}) || !reflect.DeepEqual(p.Remote, []string{`sub/we"ird ü.txt`}) {
		t.Fatalf("pending: %+v", p)
	}
}
