package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Parallel sync (v1.7): kept folders sync in up to Config.Parallel() lanes at once (setting
// syncParallel, 1–4, default 2: the server stays light). Folders wait in e.work; a lane takes
// the next one that isn't running, live-sync and newly kept folders first, so a small folder
// with a change doesn't wait behind a long timer run of a big one.
//
//   - Never the same folder twice at once (e.running); kept folders never overlap on disk (the
//     settings refuse that).
//   - Exclusive actions (Repair, allow a large deletion, Stop Keeping) wait: no lane takes a
//     new folder while one waits, and it starts when the last run ends. Conflict actions and
//     Reload still refuse while anything runs.
//   - The server memory check gates every batch of starts (timer, Sync Now, queued folders).
//   - Pacing: a folder whose last run took more than half the interval syncs on the timer
//     only every pacedInterval (live sync and Sync Now still sync it).
//   - e.syncing is "something runs": lanes, a batch waiting on the memory check, or an
//     exclusive action.

type workItem struct {
	key    string
	manual bool // Sync Now: a blocked large deletion is tried again; pacing doesn't apply
	prio   bool // live sync, a newly kept folder: before the timer's folders
	timer  bool // part of a timer (or Sync Now) batch
}

type activeRun struct {
	name  string
	files int
}

type runTimes struct {
	start time.Time
	dur   time.Duration
}

const (
	defaultParallel = 2
	maxParallel     = 4
	paceMax         = 6 * time.Hour
)

// Parallel is how many folders sync at once.
func (c Config) Parallel() int {
	if c.SyncParallel <= 0 {
		return defaultParallel
	}
	return min(c.SyncParallel, maxParallel)
}

func (c Config) interval() time.Duration {
	return time.Duration(max(60, c.SyncIntervalSeconds)) * time.Second
}

// pacedInterval is the cooldown for a completed run. Long runs leave twice
// their runtime for other activity, capped at six hours or the configured interval.
func pacedInterval(lastDur, interval time.Duration) time.Duration {
	return max(interval, min(max(2*lastDur, interval), paceMax))
}

const pacedText = "syncs less often: large folder"

// Live sync makes the timer a safety net (2.0): a folder that live sync covers (watched here,
// checked in OpenCloud) is synced by the timer at most every safetyInterval.
const (
	safetyInterval = 15 * time.Minute
	largeRun       = 2 * time.Minute  // a run longer than this: a large folder for live sync
	largeLiveGap   = 10 * time.Minute // its live-triggered runs at least this far apart
)

// timerInterval: how often the timer syncs a folder. live: live sync covers it.
func timerInterval(interval, lastDur time.Duration, live bool) time.Duration {
	base := interval
	if live {
		base = max(interval, safetyInterval)
	}
	return max(base, pacedInterval(lastDur, interval))
}

// liveGap: the least time between live-triggered runs of a folder whose last run took lastDur.
// A large folder (over largeRun) gets max(largeLiveGap, 2 × that run), so constant changes
// don't keep the server busy.
func liveGap(lastDur time.Duration) time.Duration {
	if lastDur > largeRun {
		return max(largeLiveGap, 2*lastDur)
	}
	return max(liveMinGap, lastDur)
}

// liveCoversLocked: live sync covers f: it is on, the folder is watched here, and OpenCloud
// is checked for changes (the browser sign-in). Folders that fell back keep the interval.
func (e *Engine) liveCoversLocked(f KeptFolder) bool {
	if !e.cfg.LiveOn() || !e.cfg.OIDC() || e.liveS == nil {
		return false
	}
	lf := e.liveS.folders[f.Key()]
	return lf != nil && lf.watch != nil && lf.fallback == ""
}

// pacedOutLocked: the timer skips f this time (pacing, live sync's safety net). The caller
// holds e.mu.
func (e *Engine) pacedOutLocked(f KeptFolder, now time.Time) bool {
	rt, ok := e.runTimes[f.Key()]
	if !ok || rt.start.IsZero() {
		return false
	}
	iv := e.cfg.interval()
	p := timerInterval(iv, rt.dur, e.liveCoversLocked(f))
	slack := min(time.Minute, iv/10) // the timer ticks every interval: a run started just after a tick
	return p > iv && now.Add(slack).Before(rt.start.Add(rt.dur).Add(p))
}

// scheduleNoteLocked is a synced folder's detail about how often it syncs ("" for none).
//   - covered by live sync: "Checked every N min; changes sync right away", or for a large
//     folder "Checked every N min; changes sync at most every M min (large folder)";
//   - live sync on but not covering it (fell back): "Synced every N min";
//   - live sync off: pacedText for a paced folder.
func (e *Engine) scheduleNoteLocked(f KeptFolder, dur time.Duration) string {
	iv := e.cfg.interval()
	switch {
	case e.liveCoversLocked(f) && dur > largeRun:
		return fmt.Sprintf("Checked every %d min; changes sync at most every %d min (large folder)",
			minutes(timerInterval(iv, dur, true)), minutes(liveGap(dur)))
	case e.liveCoversLocked(f):
		return fmt.Sprintf("Checked every %d min; changes sync right away", minutes(timerInterval(iv, dur, true)))
	case e.cfg.LiveOn():
		return fmt.Sprintf("Synced every %d min", minutes(timerInterval(iv, dur, false)))
	case pacedInterval(dur, iv) > iv:
		return pacedText
	}
	return ""
}

func minutes(d time.Duration) int { return max(1, int((d+30*time.Second)/time.Minute)) }

func (e *Engine) busyLocked() { e.syncing = e.lanes > 0 || e.exclOn || e.starting > 0 }

func (e *Engine) idleLocked() bool { return e.lanes == 0 && e.starting == 0 && !e.exclOn }

// timerCheckLocked: the timer batch is over when none of its folders waits or runs.
func (e *Engine) timerCheckLocked() {
	if e.timerStarting {
		return
	}
	for _, it := range e.work {
		if it.timer {
			return
		}
	}
	for _, it := range e.running {
		if it.timer {
			return
		}
	}
	e.timerOn = false
}

// startRunLocked syncs every kept folder (the timer, Sync Now: only nil), or the folders in
// only (queued: kept meanwhile, live sync) first. The caller holds e.mu.
func (e *Engine) startRunLocked(manual bool, only map[string]bool) {
	if e.quitting {
		return
	}
	now := time.Now()
	var folders []KeptFolder
	for _, f := range e.cfg.Kept {
		if only != nil && !only[f.Key()] {
			continue
		}
		if only == nil && !manual && e.pacedOutLocked(f, now) {
			continue
		}
		folders = append(folders, f)
	}
	timer := only == nil
	if timer {
		e.nextSyncAt = now.Add(e.cfg.interval())
	}
	if len(folders) == 0 {
		return
	}
	if timer {
		e.timerOn, e.timerStarting = true, true
	}
	e.starting++
	if e.startingKeys == nil {
		e.startingKeys = map[string]int{}
	}
	for _, f := range folders {
		e.startingKeys[f.Key()]++
	}
	e.busyLocked()
	e.workers.Go(func() {
		reason := e.serverTooBusy()
		e.mu.Lock()
		e.starting--
		for _, f := range folders {
			if e.startingKeys[f.Key()]--; e.startingKeys[f.Key()] <= 0 {
				delete(e.startingKeys, f.Key())
			}
		}
		if timer {
			e.timerStarting = false
		}
		if reason == "" && !e.quitting {
			for _, f := range folders {
				e.enqueueLocked(workItem{key: f.Key(), manual: manual, prio: !timer, timer: timer})
			}
		}
		e.timerCheckLocked()
		e.dispatchLocked()
		e.busyLocked()
		idle := e.idleLocked()
		e.mu.Unlock()
		if reason != "" {
			e.skipFolders(folders, reason, !timer)
		}
		if idle {
			e.runsIdle()
		}
	})
}

// skipFolders: the server check kept this batch from starting. A warning or a running sync isn't
// hidden behind "skipped", and a change live sync saw (live) stays noted, so it is tried again
// after the usual gap instead of at the next safety check.
func (e *Engine) skipFolders(folders []KeptFolder, reason string, live bool) {
	e.mu.Lock()
	var skipped []KeptFolder
	for _, f := range folders {
		key := f.Key()
		if s := e.status[key]; s != nil && s.State != StNeedsRepair && s.State != StBigDeletion && s.State != StSyncing {
			skipped = append(skipped, f)
		}
		if live && !e.isRunningLocked(key) {
			e.waitAgainLocked(key)
		}
	}
	e.mu.Unlock()
	for _, f := range skipped {
		e.setState(f, StSkipped, reason)
	}
}

// waitAgainLocked: a folder live sync (or keeping it) had started didn't sync after all. Its
// change is noted again and tried after the usual gap; without live sync the next interval has it.
func (e *Engine) waitAgainLocked(key string) {
	l := e.live()
	lf := l.folders[key]
	if lf == nil {
		if s := e.status[key]; s != nil {
			s.Pending = false
		}
		return
	}
	trig := l.triggered[key]
	delete(l.triggered, key)
	now := l.now()
	if !lf.pending {
		lf.pending, lf.first = true, now
	}
	lf.local, lf.server = lf.local || trig != "server change", lf.server || trig == "server change"
	lf.last, lf.lastLive = now, now
	if s := e.status[key]; s != nil {
		s.Pending = true
	}
}

// enqueueLocked adds a folder to the waiting list, or merges it with its waiting entry.
func (e *Engine) enqueueLocked(it workItem) {
	if _, ok := e.running[it.key]; ok && !it.prio {
		return // the timer: the run going on now covers it
	}
	for i := range e.work {
		if e.work[i].key == it.key {
			e.work[i].prio = e.work[i].prio || it.prio
			e.work[i].manual = e.work[i].manual || it.manual
			e.work[i].timer = e.work[i].timer || it.timer
			return
		}
	}
	e.work = append(e.work, it)
	e.batchN++
}

// waitingLocked: the folder waits to sync (queued, or in the waiting list).
func (e *Engine) waitingLocked(key string) bool {
	if e.queued[key] || e.startingKeys[key] > 0 {
		return true
	}
	for _, it := range e.work {
		if it.key == key {
			return true
		}
	}
	return false
}

// unqueueLocked: a sync of the folder starts, so what waited for it is done by it.
func (e *Engine) unqueueLocked(key string) {
	delete(e.queued, key)
	for i := 0; i < len(e.work); i++ {
		if e.work[i].key == key {
			e.work = append(e.work[:i], e.work[i+1:]...)
			e.batchDone++ // counted as done with this run
			i--
		}
	}
}

func (e *Engine) canStartLocked() bool {
	// Settings saved during a run wait for all runs to end (Reload), then apply to what follows.
	return !e.holdRuns && !e.quitting && !e.exclOn && len(e.exclQ) == 0 && !e.cfg.Paused &&
		e.cfgErr == nil && !e.signedOut && !reloadRetrying.Load()
}

// pickLocked takes the next folder to sync: live/new ones first, then the timer's, skipping
// folders that sync now.
func (e *Engine) pickLocked() (workItem, bool) {
	if !e.canStartLocked() {
		if e.cfg.Paused || e.quitting || e.signedOut {
			// The timer's folders sync again after resuming. What live sync or a new folder
			// queued is kept: the timer alone might not come back to it for hours.
			for _, it := range e.work {
				if it.prio && !e.quitting {
					e.queueLocked(it.key)
				}
			}
			e.work = nil
		}
		return workItem{}, false
	}
	for _, wantPrio := range []bool{true, false} {
		for i, it := range e.work {
			if it.prio == wantPrio && !e.isRunningLocked(it.key) {
				e.work = append(e.work[:i], e.work[i+1:]...)
				return it, true
			}
		}
	}
	return workItem{}, false
}

func (e *Engine) isRunningLocked(key string) bool {
	_, ok := e.running[key]
	return ok
}

// dispatchLocked starts lanes for the folders that can start now.
func (e *Engine) dispatchLocked() {
	if !e.canStartLocked() {
		return
	}
	avail, seen := 0, map[string]bool{}
	for _, it := range e.work {
		if !e.isRunningLocked(it.key) && !seen[it.key] {
			seen[it.key] = true
			avail++
		}
	}
	for e.lanes < e.cfg.Parallel() && avail > 0 {
		e.lanes++
		avail--
		e.workers.Go(e.lane)
	}
	e.busyLocked()
}

// lane syncs waiting folders one after another until none is left for it.
func (e *Engine) lane() {
	for {
		e.mu.Lock()
		it, ok := e.pickLocked()
		if !ok {
			e.lanes--
			e.timerCheckLocked()
			e.busyLocked()
			idle := e.idleLocked()
			e.mu.Unlock()
			if idle {
				e.runsIdle()
			}
			e.notify()
			return
		}
		var f KeptFolder
		found := false
		for _, k := range e.cfg.Kept {
			if k.Key() == it.key {
				f, found = k, true
			}
		}
		state := ""
		if s := e.status[it.key]; s != nil {
			state = s.State
		}
		e.running[it.key] = it
		e.mu.Unlock()
		if found {
			e.runItem(f, it, state)
		}
		e.mu.Lock()
		delete(e.running, it.key)
		e.batchDone++
		e.timerCheckLocked()
		e.mu.Unlock()
		e.notify()
	}
}

// runItem syncs one folder of a batch (what the sequential run did for each folder).
func (e *Engine) runItem(f KeptFolder, it workItem, state string) {
	if r := e.needsRepairReason(f); r != "" {
		if exists(e.stateFile(f, ".drift-parked")) {
			e.syncFolder(f, modeDriftRetry)
		} else if isExcludesReason(r) && e.excludesRecoverDue(f) {
			e.syncFolder(f, modeExcludesRecover)
		} else {
			e.setState(f, StNeedsRepair, r)
		}
		return
	}
	if state == StBigDeletion && !it.manual {
		return
	}
	e.syncFolder(f, modeNormal)
}

// runsIdle: the last run ended. Settings saved meanwhile are applied, then a waiting
// exclusive action runs, else the folders queued meanwhile start.
func (e *Engine) runsIdle() {
	for try := 0; try < 2 && reloadRetrying.Swap(false); try++ { // settings saved from here on set it again
		switch err := e.Reload(); {
		case errors.Is(err, errSyncRunning): // not idle after all: the next end applies it (once more now, if that was just now)
			reloadRetrying.Store(true)
		case err == nil:
			e.logLine("settings applied after the sync finished")
		default: // Reload keeps the error for the status; nothing syncs until it is fixed
			e.logLine("couldn't apply saved settings: %v", err)
		}
	}
	e.mu.Lock()
	if strings.HasSuffix(e.message, takesEffectLater) && !reloadRetrying.Load() {
		e.message = ""
	}
	if !e.idleLocked() {
		e.mu.Unlock()
		return
	}
	if e.message == stoppingText {
		e.message = ""
	}
	e.batchN, e.batchDone = 0, 0
	if len(e.exclQ) > 0 && !e.quitting {
		body := e.exclQ[0]
		e.exclQ = e.exclQ[1:]
		e.exclOn = true
		e.busyLocked()
		e.workers.Go(func() {
			defer e.exclEnd()
			body()
		})
		e.mu.Unlock()
		e.notify()
		return
	}
	e.startQueuedLocked()
	e.dispatchLocked() // folders that waited for the reload
	e.mu.Unlock()
	e.notify()
}

// exclusive runs body as the only sync activity: now, or when the running syncs end (no
// new folder starts meanwhile).
func (e *Engine) exclusive(body func()) error {
	_, err := e.exclusiveQ(body)
	return err
}

// exclusiveQ is exclusive that also says whether body had to wait (it runs later, on its own).
func (e *Engine) exclusiveQ(body func()) (queued bool, err error) {
	e.mu.Lock()
	if e.quitting {
		e.mu.Unlock()
		return false, errors.New("OpenCloud Bar is shutting down")
	}
	if e.exclOn || len(e.exclQ) > 0 {
		e.mu.Unlock()
		return false, fmt.Errorf("another action is waiting for the running sync; try again when it finishes")
	}
	if !e.idleLocked() {
		e.exclQ = append(e.exclQ, body)
		e.mu.Unlock()
		e.notify()
		return true, nil
	}
	e.exclOn = true
	e.busyLocked()
	e.workers.Go(func() {
		defer e.exclEnd()
		body()
	})
	e.mu.Unlock()
	return false, nil
}

func (e *Engine) exclEnd() {
	e.mu.Lock()
	e.exclOn = false
	e.busyLocked()
	e.mu.Unlock()
	e.runsIdle()
}

// startQueuedLocked starts the queued folders (kept meanwhile, live sync), ahead of the
// timer's, unless syncing is off or an exclusive action waits.
func (e *Engine) startQueuedLocked() {
	if len(e.queued) > 0 && e.canStartLocked() && e.cfg.Configured() {
		only := e.queued
		e.queued = nil
		e.startRunLocked(false, only)
	}
}

// queueLocked adds folders to the next queued run.
func (e *Engine) queueLocked(keys ...string) {
	if e.queued == nil {
		e.queued = map[string]bool{}
	}
	for _, k := range keys {
		e.queued[k] = true
	}
}

// activitySummaryLocked is the menu's first line while syncing.
func (e *Engine) activitySummaryLocked() string {
	switch len(e.active) {
	case 0:
		return "Syncing…"
	case 1:
		for _, a := range e.active {
			idx, n := e.batchDone+1, e.batchN
			if n <= 1 || idx > n {
				idx, n = 1, 1
			}
			return activityText(a.name, idx, n, a.files)
		}
	}
	files := 0
	for _, a := range e.active {
		files += a.files
	}
	s := fmt.Sprintf("Syncing %d folders", len(e.active))
	switch {
	case files == 1:
		s += " · 1 file"
	case files > 1:
		s += fmt.Sprintf(" · %d files", files)
	}
	return s + "…"
}

// noteRunLocked records a run's times (pacing) and says when a folder syncs less often.
func (e *Engine) noteRunLocked(f KeptFolder, start time.Time, ok bool) {
	if !ok {
		// Retry on the normal schedule after a failed or interrupted run.
		e.runTimes[f.Key()] = runTimes{start: time.Now()}
		return
	}
	dur := time.Since(start)
	e.runTimes[f.Key()] = runTimes{start: start, dur: dur}
	if s := e.status[f.Key()]; s != nil && s.State == StOK {
		// Only our own note is replaced: another detail set on success stays.
		if e.noteSet == nil {
			e.noteSet = map[string]string{}
		}
		if s.Detail == "" || s.Detail == e.noteSet[f.Key()] {
			s.Detail = e.scheduleNoteLocked(f, dur)
			e.noteSet[f.Key()] = s.Detail
		}
	}
}
