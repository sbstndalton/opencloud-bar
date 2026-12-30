package main

// Deletions a merge would undo. A merge (`bisync --resync --resync-mode newer`: Repair, the
// merge after an excludes change) keeps every file found on either side, so a file deleted on
// one side since the last good sync comes back from the other. bisync's listings in the work
// folder (<work>/*.path1.lst for this computer, *.path2.lst for OpenCloud) say what both sides
// held after that sync; comparing them with both sides now finds those deletions.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// listEntry is one file or folder in a listing.
type listEntry struct {
	Size int64
	Mod  time.Time
	Dir  bool
}

// pendingDeletions: what was deleted on one side since the last good sync and is still,
// unchanged, on the other side, so a merge would bring it back.
type pendingDeletions struct {
	Local  []string `json:"local"`  // deleted on this computer, still in OpenCloud
	Remote []string `json:"remote"` // deleted in OpenCloud, still on this computer
	// Top-most folders deleted on one side and still on the other.
	LocalDirs  []string `json:"localDirs,omitempty"`
	RemoteDirs []string `json:"remoteDirs,omitempty"`
	// Deleted on one side but changed on the other since: the change wins, they come back.
	Changed int `json:"changed"`
}

// Count is the number of files a merge would bring back.
func (p pendingDeletions) Count() int { return len(p.Local) + len(p.Remote) }

// Sample is up to n of those files (for a dialog), sorted.
func (p pendingDeletions) Sample(n int) []string {
	all := append(append([]string{}, p.Local...), p.Remote...)
	sort.Strings(all)
	if len(all) > n {
		all = all[:n]
	}
	return all
}

// Text says what a merge would do with them, for the Repair confirmation; "" when nothing.
func (p pendingDeletions) Text() string {
	n := p.Count()
	if n == 0 {
		return ""
	}
	where := ""
	switch {
	case len(p.Remote) == 0:
		where = " on this computer"
	case len(p.Local) == 0:
		where = " in OpenCloud"
	}
	files := "files"
	if n == 1 {
		files = "file"
	}
	s := fmt.Sprintf("%d %s deleted%s since the last good sync will come back", n, files, where)
	if ex := p.Sample(3); len(ex) > 0 {
		s += " (" + strings.Join(ex, ", ")
		if n > len(ex) {
			s += ", …"
		}
		s += ")"
	}
	return s
}

// reListingLine is "<flags> <size> <hash> <id> <modtime> <quoted name>", as rclone writes it.
var reListingLine = regexp.MustCompile(`^(\S)\s+(-?\d+) (\S+) (\S+) (\S+) (".*")$`)

const listingTimeFmt = "2006-01-02T15:04:05.000000000-0700"

// parseListing reads a bisync listing file. Lines it can't read are an error: a listing only
// partly understood must not count the rest as deleted.
func parseListing(r io.Reader) (map[string]listEntry, error) {
	out := map[string]listEntry{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := reListingLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("unreadable listing line %q", line)
		}
		name, err := strconv.Unquote(m[6])
		if err != nil {
			return nil, fmt.Errorf("unreadable name in listing line %q", line)
		}
		size, _ := strconv.ParseInt(m[2], 10, 64)
		mod, err := time.Parse(listingTimeFmt, m[5])
		if err != nil {
			return nil, fmt.Errorf("unreadable time in listing line %q", line)
		}
		out[name] = listEntry{Size: size, Mod: mod, Dir: m[1] == "d"}
	}
	return out, sc.Err()
}

func readListingFile(p string) (map[string]listEntry, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseListing(f)
}

// findListings returns the folder's last listings (this computer's, OpenCloud's): the newest
// pair in the work folder. ok is false when there are none.
func findListings(work string) (p1, p2 string, ok bool) {
	matches, _ := filepath.Glob(filepath.Join(work, "*.path1.lst"))
	var best time.Time
	for _, m := range matches {
		other := strings.TrimSuffix(m, ".path1.lst") + ".path2.lst"
		st1, err1 := os.Stat(m)
		_, err2 := os.Stat(other)
		if err1 != nil || err2 != nil {
			continue
		}
		if !ok || st1.ModTime().After(best) {
			p1, p2, best, ok = m, other, st1.ModTime(), true
		}
	}
	return
}

// sameFile: unchanged since the listing (size, and the time to the second: WebDAV keeps seconds).
func sameFile(a, b listEntry) bool {
	d := a.Mod.Sub(b.Mod)
	if d < 0 {
		d = -d
	}
	return a.Size == b.Size && d <= time.Second
}

// comparePending finds the deletions a merge would undo. last1/last2 are the last listings,
// now1/now2 both sides now (with the folder's current excludes).
func comparePending(last1, last2, now1, now2 map[string]listEntry) (pendingDeletions, error) {
	var p pendingDeletions
	files := func(m map[string]listEntry) int {
		n := 0
		for _, e := range m {
			if !e.Dir {
				n++
			}
		}
		return n
	}
	// An emptied side is a missing disk or a vanished server folder, not deletions.
	if files(now1) == 0 && files(last1) > 0 {
		return p, errors.New("this computer's copy is empty")
	}
	if files(now2) == 0 && files(last2) > 0 {
		return p, errors.New("the copy in OpenCloud is empty")
	}
	side := func(lastGone, lastOther, nowGone, nowOther map[string]listEntry) (gone, dirs []string) {
		for name, was := range lastGone {
			if _, still := nowGone[name]; still {
				continue
			}
			cur, there := nowOther[name]
			if !there || cur.Dir != was.Dir {
				continue // gone on both sides (or a file became a folder): nothing comes back
			}
			if was.Dir {
				dirs = append(dirs, name)
				continue
			}
			if old, ok := lastOther[name]; ok && sameFile(cur, old) {
				gone = append(gone, name)
			} else {
				p.Changed++ // changed on the other side since: that change wins
			}
		}
		sort.Strings(gone)
		return gone, topDirs(dirs)
	}
	p.Local, p.LocalDirs = side(last1, last2, now1, now2)
	p.Remote, p.RemoteDirs = side(last2, last1, now2, now1)
	return p, nil
}

// topDirs drops folders inside another folder of the list.
func topDirs(dirs []string) []string {
	sort.Strings(dirs)
	var out []string
	for _, d := range dirs {
		if len(out) > 0 && strings.HasPrefix(d, out[len(out)-1]+"/") {
			continue
		}
		out = append(out, d)
	}
	return out
}

// lsjsonEntry is one line of `rclone lsjson`.
type lsjsonEntry struct {
	Path    string
	Size    int64
	ModTime time.Time
	IsDir   bool
}

const pendingListTimeout = 3 * time.Hour

// listNow lists one side as it is now, with the folder's excludes.
func (e *Engine) listNow(ctx context.Context, cfg Config, filters, target string) (map[string]listEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, pendingListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cfg.Rclone(), "lsjson", "-R", "--no-mimetype", "--filter-from", filters,
		"--checkers", strconv.Itoa(cfg.syncCheckers()), "--color", "NEVER", target)
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = envFor(cfg)
	hideWindow(cmd)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	done, err := e.startCommand(cmd)
	if err == nil {
		err = <-done
	}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("couldn't list %s: %w: %s", target, err, strings.TrimSpace(lastLine(errb.String())))
	}
	var list []lsjsonEntry
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		return nil, fmt.Errorf("couldn't read the listing of %s: %v", target, err)
	}
	m := make(map[string]listEntry, len(list))
	for _, en := range list {
		m[en.Path] = listEntry{Size: en.Size, Mod: en.ModTime, Dir: en.IsDir}
	}
	return m, nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// localPathFile, in the work folder, says which local folder the sync history is about.
const localPathFile = "local.txt"

// historyProblem says why the folder's listings can't be compared with both sides now: they are
// from another server or account, or another local folder. Everything missing there would then
// look deleted, and keeping it deleted would move the user's files away.
func historyProblem(r folderRun) error {
	if b, err := os.ReadFile(r.serverFile); err != nil || string(b) != r.cfg.ServerIdentityFor(r.f) {
		return errors.New("the sync history is from another server or account")
	}
	if b, err := os.ReadFile(filepath.Join(r.work, localPathFile)); err == nil && string(b) != r.local {
		return errors.New("the sync history is from another folder on this computer")
	}
	if emptyListings(r.work) && !exists(filepath.Join(r.work, emptyNote)) {
		return errors.New("the sync history was lost") // deletions can't be told from it
	}
	return nil // no local.txt: from before 2.8
}

// keepGoodListings copies the listings of a good sync over the older ones that rclone's --recover
// goes back to after a run that was cut off. rclone itself keeps none after a merge, and else the
// ones from a sync earlier: files deleted or excluded since would then look different from what
// they are.
func keepGoodListings(work string) {
	p1, p2, ok := findListings(work)
	if !ok {
		return
	}
	for _, p := range []string{p1, p2} {
		if b, err := os.ReadFile(p); err == nil {
			_ = writePrivateFile(p+"-old", b)
			_ = writePrivateFile(p+"-good", b) // ours: rclone never touches it
		}
	}
}

// restoreGoodListings puts the last good sync's listings back after rclone was killed: it may
// have been writing them, and half a listing looks like files that appeared or went.
func restoreGoodListings(work string) {
	good, _ := filepath.Glob(filepath.Join(work, "*.lst-good"))
	for _, g := range good {
		if b, err := os.ReadFile(g); err == nil {
			p := strings.TrimSuffix(g, "-good")
			_ = writePrivateFile(p+"-old", b)
			_ = writePrivateFile(p, b)
		}
	}
}

// emptyNote is the file in the work folder that says the folder was empty on both sides at its
// last good sync.
const emptyNote = "empty"

// emptyHistory: the folder's last good sync found nothing on either side. The listings alone
// don't tell: after a run that was cut off, rclone goes back to an older one, which can be empty.
func emptyHistory(work string) bool {
	if exists(filepath.Join(work, localPathFile)) { // synced by 2.8 or later
		return exists(filepath.Join(work, emptyNote))
	}
	return emptyListings(work)
}

// noteEmpty records after a good sync whether both sides hold nothing.
func noteEmpty(work string) {
	if p := filepath.Join(work, emptyNote); emptyListings(work) {
		_ = os.WriteFile(p, nil, 0o600)
	} else {
		_ = os.Remove(p)
	}
}

// emptyListings: the folder's last listings are there and hold nothing, on either side.
func emptyListings(work string) bool {
	p1, p2, ok := findListings(work)
	for _, p := range []string{p1, p2} {
		if !ok {
			return false
		}
		if st, err := os.Stat(p); err != nil || st.Size() > 1<<10 { // one header line
			return false
		}
		l, err := readListingFile(p)
		ok = err == nil && len(l) == 0
	}
	return ok
}

// pendingFor checks one folder: its last listings against both sides now.
func (e *Engine) pendingFor(r folderRun) (pendingDeletions, error) {
	if err := historyProblem(r); err != nil {
		return pendingDeletions{}, err
	}
	p1, p2, ok := findListings(r.work)
	if !ok {
		return pendingDeletions{}, errors.New("no sync history to compare with")
	}
	last1, err := readListingFile(p1)
	if err != nil {
		return pendingDeletions{}, err
	}
	last2, err := readListingFile(p2)
	if err != nil {
		return pendingDeletions{}, err
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	var lists [2]map[string]listEntry
	var wg sync.WaitGroup
	for i, target := range []string{r.local, r.cfg.RemoteFor(r.f) + r.f.Path} {
		wg.Go(func() {
			list, err := e.listNow(ctx, r.cfg, r.filters, target)
			if err != nil {
				cancel(err)
				return
			}
			lists[i] = list
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return pendingDeletions{}, err
	}
	return comparePending(last1, last2, lists[0], lists[1])
}

// approvedOnly keeps the deletions the user saw and agreed to (found again now).
func approvedOnly(now, seen pendingDeletions) pendingDeletions {
	keep := func(a, b []string) []string {
		in := map[string]bool{}
		for _, s := range b {
			in[s] = true
		}
		var out []string
		for _, s := range a {
			if in[s] {
				out = append(out, s)
			}
		}
		return out
	}
	return pendingDeletions{Local: keep(now.Local, seen.Local), Remote: keep(now.Remote, seen.Remote),
		LocalDirs: keep(now.LocalDirs, seen.LocalDirs), RemoteDirs: keep(now.RemoteDirs, seen.RemoteDirs)}
}

// applyDeletions carries the deletions across before a merge: each file deleted on one side
// is moved from the other side into that side's backups (<stamp>-deleted), so the merge has
// nothing to bring back and the file can still be restored. Then the deleted folders, if
// nothing else is left in them, are removed.
func (e *Engine) applyDeletions(r folderRun, p pendingDeletions, stamp string) error {
	remote := r.cfg.RemoteFor(r.f) + r.f.Path
	bstamp := stamp + "-deleted"
	move := func(names []string, from, to string) error {
		var b strings.Builder
		for _, n := range names {
			if strings.ContainsAny(n, "\r\n") {
				continue // can't be listed in a files-from file; it comes back
			}
			b.WriteString(n + "\n")
		}
		if b.Len() == 0 {
			return nil
		}
		list := filepath.Join(r.work, "deletions.txt")
		if err := os.WriteFile(list, []byte(b.String()), 0o600); err != nil {
			return err
		}
		defer os.Remove(list)
		out, err := e.run(time.Hour, nil, r.cfg.Rclone(), "move", from, to, "--files-from-raw", list, "--no-traverse", "--log-level", "INFO")
		if err != nil {
			return fmt.Errorf("%v: %s", err, lastLine(out))
		}
		return nil
	}
	if err := move(p.Local, remote, remoteBackupDir(r.cfg.RemoteFor(r.f), r.f.StateName, bstamp)); err != nil {
		return fmt.Errorf("couldn't remove the files deleted on this computer from OpenCloud: %w", err)
	}
	if err := move(p.Remote, r.local, localBackupDir(r.cfg.StateDir, r.f.StateName, bstamp)); err != nil {
		return fmt.Errorf("couldn't remove the files deleted in OpenCloud from this computer: %w", err)
	}
	// Only empty folders go (rmdirs never removes a file).
	for _, d := range p.LocalDirs {
		_, _ = e.run(10*time.Minute, nil, r.cfg.Rclone(), "rmdirs", remote+"/"+d)
	}
	for _, d := range p.RemoteDirs {
		_, _ = e.run(10*time.Minute, nil, r.cfg.Rclone(), "rmdirs", filepath.Join(r.local, filepath.FromSlash(d)))
	}
	e.logLine("%s: carried %d deletion(s) across before the merge (copies in the %s backups)", r.f.Path, p.Count(), bstamp)
	return nil
}

// folderRunFor is the folder's paths with the current settings, for a check outside a sync.
func (e *Engine) folderRunFor(f KeptFolder) folderRun {
	cfg := e.config()
	work := cfg.workPath(f)
	return folderRun{cfg: cfg, f: f, local: cfg.Local(f), work: work, filters: cfg.filtersPath(f),
		serverFile: filepath.Join(work, "server.txt"), marker: cfg.statePath(f, ".initialised")}
}

// CheckDeletions finds what a Repair of the folder would bring back, and remembers it: a
// Repair that keeps deletions applies only what was found here (and is still so then). The
// filters file is the one the folder will sync with.
func (e *Engine) CheckDeletions(path string) (pendingDeletions, error) {
	f, ok := e.find(path)
	if !ok {
		return pendingDeletions{}, fmt.Errorf("%q isn't a kept folder", path)
	}
	r := e.folderRunFor(f)
	// Check with the excludes the merge will use, without touching the folder's filters file.
	tmp, err := os.CreateTemp("", "ocb-filters-*.txt")
	if err != nil {
		return pendingDeletions{}, err
	}
	_, _ = tmp.WriteString(filtersText(r.cfg, f))
	tmp.Close()
	defer os.Remove(tmp.Name())
	r.filters = tmp.Name()
	p, err := e.pendingFor(r)
	if err != nil {
		return p, err
	}
	e.mu.Lock()
	if e.delSeen == nil {
		e.delSeen = map[string]pendingDeletions{}
	}
	e.delSeen[f.Key()] = p
	e.mu.Unlock()
	return p, nil
}

// excludesReasonPrefix starts the needs-repair reason of a folder parked because its excludes
// changed (2.7.1, or a filters file edited by hand).
const excludesReasonPrefix = "the excludes changed"

func isExcludesReason(r string) bool { return strings.HasPrefix(r, excludesReasonPrefix) }

// excludesRecoverDue: a folder parked because its excludes changed is checked once for each
// time it was parked (the reason file's time), not every interval.
func (e *Engine) excludesRecoverDue(f KeptFolder) bool {
	st, err := os.Stat(e.stateFile(f, ".needs-repair"))
	if err != nil || !exists(e.stateFile(f, ".initialised")) {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.exclTried == nil {
		e.exclTried = map[string]time.Time{}
	}
	if t, ok := e.exclTried[f.Key()]; ok && t.Equal(st.ModTime()) {
		return false
	}
	e.exclTried[f.Key()] = st.ModTime()
	return true
}

// recoverExcludes: the folder was parked because its excludes changed. If no deletion is
// waiting to reach the other side, the merge can't bring anything back: it merges now, as
// after an excludes change the app made itself. Otherwise it keeps waiting for Repair, which
// says what would come back.
func (e *Engine) recoverExcludes(r folderRun, reason string) bool {
	f := r.f
	p, err := e.pendingFor(r)
	if err != nil {
		e.logLine("%s: parked after an excludes change; can't check for deletions (%v); waiting for Repair", f.Path, err)
		e.setState(f, StNeedsRepair, reason)
		return false
	}
	if n := p.Count(); n > 0 {
		e.logLine("%s: parked after an excludes change; %d deletion(s) would come back, so it waits for Repair", f.Path, n)
		e.setState(f, StNeedsRepair, reason)
		return false
	}
	e.logLine("%s: parked after an excludes change; no deletions pending, merging", f.Path)
	_ = os.WriteFile(r.cfg.statePath(f, ".filters-upgraded"), nil, 0o600) // if it is cut off, the next sync goes on
	_ = os.Remove(r.cfg.statePath(f, ".needs-repair"))
	_ = os.Remove(r.cfg.statePath(f, ".drift-parked"))
	return e.filtersUpgradeMerge(r)
}

// takeRepairKeep: whether the Repair about to run keeps deletions (asked once).
func (e *Engine) takeRepairKeep(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	k := e.repairKeep[key]
	delete(e.repairKeep, key)
	return k
}

// keepDeletions checks the folder again and carries across the deletions the user saw.
func (e *Engine) keepDeletions(r folderRun) error {
	e.mu.Lock()
	seen, ok := e.delSeen[r.f.Key()]
	delete(e.delSeen, r.f.Key())
	e.mu.Unlock()
	if !ok {
		return errors.New("no check to go by")
	}
	now, err := e.pendingFor(r)
	if err != nil {
		return err
	}
	p := approvedOnly(now, seen)
	if p.Count() == 0 && len(p.LocalDirs)+len(p.RemoteDirs) == 0 {
		return nil
	}
	return e.applyDeletions(r, p, backupStamp(time.Now()))
}

// repairCheckResult is what the Repair confirmation shows.
type repairCheckResult struct {
	Checked bool     `json:"checked"` // false: couldn't check (Error says why)
	Count   int      `json:"count"`   // files that would come back
	Changed int      `json:"changed"` // deleted on one side, changed on the other: they come back
	Text    string   `json:"text,omitempty"`
	Sample  []string `json:"sample,omitempty"`
	Error   string   `json:"error,omitempty"`
}

func (e *Engine) repairCheck(path string) repairCheckResult {
	p, err := e.CheckDeletions(path)
	if err != nil {
		return repairCheckResult{Error: err.Error()}
	}
	return repairCheckResult{Checked: true, Count: p.Count(), Changed: p.Changed, Text: p.Text(), Sample: p.Sample(10)}
}
