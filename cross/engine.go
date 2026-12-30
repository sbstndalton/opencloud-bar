package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Folder states, mirroring the macOS app.
const (
	StIdle        = "idle"
	StSyncing     = "syncing"
	StOK          = "ok"
	StSkipped     = "skipped"
	StFailed      = "failed"
	StNeedsRepair = "needs-repair"   // user must choose repair (a merge of both sides)
	StBigDeletion = "large-deletion" // bisync refused: deletions exceeded the 25% limit
)

type FolderStatus struct {
	Path        string     `json:"path"`            // KeptFolder.Key(): the path, or "<space id>:<path>"
	Space       string     `json:"space,omitempty"` // the space's name; empty for the personal space
	Name        string     `json:"name"`
	State       string     `json:"state"`
	Detail      string     `json:"detail,omitempty"`
	LastSuccess time.Time  `json:"lastSuccess,omitempty"`
	Local       string     `json:"local"`
	Conflicts   []Conflict `json:"conflicts,omitempty"` // conflict copies in the local copy (conflicts.go)
	Pending     bool       `json:"pending,omitempty"`   // live sync: a change was seen, a sync follows soon
	// Quiet: a first failure that looks like a network blip; shown, but not notified (the
	// next failed run in a row is).
	Quiet bool `json:"quiet,omitempty"`
	// BlockGen counts how often the folder entered the large-deletion state. Allow Large
	// Deletion approves one specific block; a newer block is a different deletion set.
	BlockGen int `json:"blockGen,omitempty"`
}

type Status struct {
	Summary      string         `json:"summary"`
	Message      string         `json:"message,omitempty"`
	TunnelUp     bool           `json:"tunnelUp"`
	DriveMounted bool           `json:"driveMounted"`
	DriveWanted  bool           `json:"driveWanted"`
	Syncing      bool           `json:"syncing"`
	UseTunnel    bool           `json:"useTunnel"`
	SignedOut    bool           `json:"signedOut,omitempty"` // browser sign-in is missing or was revoked
	Folders      []FolderStatus `json:"folders"`
	ConfigError  string         `json:"configError,omitempty"`
	Paused       bool           `json:"paused,omitempty"`      // kept folders don't sync until resumed
	PausedUntil  string         `json:"pausedUntil,omitempty"` // RFC 3339: the pause ends by itself then
	Update       UpdateState    `json:"update"`
	Conflicts    int            `json:"conflicts,omitempty"` // conflict copies over all kept folders
	Storage      *quotaInfo     `json:"storage,omitempty"`   // the personal space's quota, last checked
}

// Engine runs the SSH tunnel, the on-demand drive (rclone mount) and the two-way sync
// (rclone bisync). One mutex guards all state; only one bisync runs at a time.
type Engine struct {
	mu           sync.Mutex
	cfg          Config
	cfgErr       error
	status       map[string]*FolderStatus
	message      string
	syncing      bool
	quitting     bool
	shutdownDone chan struct{}
	// Folders kept while a sync ran: their first sync runs right after it (keys).
	queued map[string]bool
	liveS  *liveState // live sync (watch.go)
	// failStreak: failed runs in a row per folder (a single network blip isn't notified).
	failStreak map[string]int

	signedOut     bool // OIDC only: no usable sign-in; nothing runs until the user signs in
	authRetryAt   time.Time
	authBackoff   time.Duration
	authLastError string

	tunnel        *exec.Cmd
	tunnelDone    chan struct{}
	tunnelRetryAt time.Time

	mount          *exec.Cmd
	mountDone      chan struct{}
	mountedTarget  string
	mountedRCPort  int
	mountWanted    bool
	mountStarted   time.Time
	mountRetryAt   time.Time
	mountBackoff   time.Duration
	unmountRequest bool
	// Restarting the drive for new settings (a bandwidth limit): remountRequest marks the
	// unmount as ours, so the mount's exit isn't taken for an eject; remountPending retries
	// while the drive is busy.
	remountRequest bool
	remountPending bool
	remountRetryAt time.Time

	cmds          map[*exec.Cmd]*child // running sync, listing and other engine commands
	workers       sync.WaitGroup
	lastSuccessMu sync.Mutex
	nextSyncAt    time.Time
	changed       chan struct{} // pinged whenever status changes (for the tray)

	// The drive's remote-control port only answers with these (random each start).
	rcUser, rcPass string

	updates *updater

	// Storage quota (quota.go): when it was last checked, and what it said.
	quotaAt    time.Time
	quotaBusy  bool
	quotaShown *quotaInfo
	quotaGen   uint64 // bumped when the quota state is reset (sign-out, sign-in, other server)
	quotaID    string // server|account the quota on hand is from

	// OpenCloud notifications (servernotes.go).
	snAt          time.Time // no poll before this
	snBusy        bool
	snFails       int // errors in a row
	snServerFails int // consecutive 5xx errors
	snLastError   string
	snOff         bool // the server has no notifications service: no polling this session
	snGen         uint64
	snID          string // server|account the seen ids are from
	snSeen        srvSeen
	snLoaded      bool // snSeen was read from the file

	notes      notifyState // what has been announced (notify.go)
	autoMerged []string    // folders merged automatically since the last notification check
	// conflict copies found since the last notification check
	newConflicts []conflictBatch

	// Parallel sync (sched.go).
	lanes         int
	running       map[string]workItem
	work          []workItem
	starting      int // batches waiting on the server memory check
	timerOn       bool
	timerStarting bool
	exclQ         []func()
	exclOn        bool
	holdRuns      bool           // tests: queued folders wait
	startingKeys  map[string]int // folders of batches waiting on the memory check
	runTimes      map[string]runTimes
	noteSet       map[string]string // the schedule note last put in each folder's Detail
	// What the running syncs are doing, for "Syncing “X” (2 of 3) · 12 files…".
	active            map[string]*activeRun
	batchN, batchDone int
	transfers         map[string][]Transfer // files in flight per folder key, from the progress blocks (transfers.go)
	driveQ            driveQueueCache
	// Deletions a merge would undo (pending.go): what the last check found per folder, the
	// Repairs that keep them deleted, and when each folder parked after an excludes change
	// was last checked.
	delSeen    map[string]pendingDeletions
	repairKeep map[string]bool
	exclTried  map[string]time.Time
}

const (
	syncIdleTimeout = 30 * time.Minute
	syncHardTimeout = 12 * time.Hour
	// After an interrupt rclone gives bisync 30 s to wrap up, cancels, then waits up to 60 s for
	// it to save its state (cmd/bisync/operations.go): killing it sooner would lose the history.
	commandGrace  = 95 * time.Second
	shutdownGrace = 2 * time.Minute
)

func NewEngine() *Engine {
	cfg, err := loadConfig()
	e := &Engine{cfg: cfg, cfgErr: err, status: map[string]*FolderStatus{},
		mountWanted: cfg.Mounting(), mountBackoff: 5 * time.Second, changed: make(chan struct{}, 1),
		rcUser: "ocb-" + randomToken()[:12], rcPass: randomToken(), updates: newUpdater(),
		cmds: map[*exec.Cmd]*child{}, running: map[string]workItem{}, runTimes: map[string]runTimes{}, active: map[string]*activeRun{}}
	e.signedOut = cfg.OIDC() && cfg.Configured() && !haveCredentials(cfg)
	e.quotaID = quotaIdentity(cfg)
	e.snID = e.quotaID
	e.refreshStatusLocked()
	return e
}

const signedOutMessage = "Signed out: choose Set Up / Sign In…"

// markSignedOut stops all activity until the user signs in again.
func (e *Engine) markSignedOut() {
	e.mu.Lock()
	e.signedOut = true
	e.message = signedOutMessage
	e.resetQuotaLocked(e.cfg)
	e.mu.Unlock()
	e.logLine("signed out (sign-in missing or revoked)")
	e.notify()
}

// authReady is true when work may proceed. In OIDC mode it also keeps the cached access token
// fresh (rclone only asks for a new one after a 401), and notices a revoked sign-in.
func (e *Engine) authReady() bool {
	e.mu.Lock()
	cfg := e.cfg
	skip := e.quitting || e.cfgErr != nil || !cfg.OIDC() || !cfg.Configured()
	out, retry := e.signedOut, e.authRetryAt
	e.mu.Unlock()
	if skip {
		return true
	}
	if out {
		return false
	}
	if time.Now().Before(retry) {
		return true
	}
	_, err := accessToken(cfg.ServerURL)
	e.mu.Lock()
	if e.quitting || e.cfg.ServerURL != cfg.ServerURL || e.signedOut {
		e.mu.Unlock()
		return false
	}
	if errors.Is(err, errSignedOut) {
		e.mu.Unlock()
		e.markSignedOut()
		return false
	}
	logError := e.noteAuthResultLocked(err, time.Now())
	e.mu.Unlock()
	if logError {
		e.logLine("token refresh failed: %v", err)
	}
	return true
}

// noteAuthResultLocked schedules the next refresh and reports whether this error is new.
func (e *Engine) noteAuthResultLocked(err error, now time.Time) bool {
	if err == nil {
		e.authRetryAt, e.authBackoff, e.authLastError = time.Time{}, 0, ""
		if strings.HasPrefix(e.message, signInCheckFailed) {
			e.message = ""
		}
		return false
	}
	e.authBackoff = min(max(2*e.authBackoff, 30*time.Second), 5*time.Minute)
	e.authRetryAt = now.Add(e.authBackoff)
	msg := err.Error()
	if e.authBackoff >= 2*time.Minute { // not just a moment's trouble
		e.message = signInCheckFailed + msg
	}
	logError := msg != e.authLastError
	e.authLastError = msg
	return logError
}

const signInCheckFailed = "Couldn't check the sign-in, so nothing syncs; trying again: "

// errUploadsUnknown: Quit and Sign Out ask first when the upload count can't be read (fail closed).
var errUploadsUnknown = errors.New("couldn't check whether files written to the drive have finished uploading")

var errUploading = errors.New("file(s) written to the drive haven't finished uploading")

// askUploads: err is one the user can go on from anyway (quit or sign out while files upload).
func askUploads(err error) bool {
	return errors.Is(err, errUploading) || errors.Is(err, errUploadsUnknown)
}

// uploadsBlock returns an error when files may still be uploading: a count, or "unknown".
func (e *Engine) uploadsBlock() error {
	switch n := e.PendingUploads(); {
	case n < 0:
		return errUploadsUnknown
	case n > 0:
		return fmt.Errorf("%d %w", n, errUploading)
	}
	return nil
}

// SignOut forgets the sign-in, stops the drive and waits for the next sign-in. Unless force is
// set it refuses while files may still be uploading (the caller asks the user, then forces).
func (e *Engine) SignOut(force bool) error {
	if !force {
		if err := e.uploadsBlock(); err != nil {
			return err
		}
	}
	if err := logout(); err != nil {
		return err
	}
	e.mu.Lock()
	e.signedOut = true
	e.message = signedOutMessage
	e.resetQuotaLocked(e.cfg)
	m, t := e.mount, e.tunnel
	if m != nil {
		e.unmountRequest = true
	}
	e.mu.Unlock()
	if m != nil {
		_ = e.unmount(m)
	}
	if t != nil && t.Process != nil {
		_ = t.Process.Kill()
	}
	e.notify()
	return nil
}

func (e *Engine) notify() {
	select {
	case e.changed <- struct{}{}:
	default:
	}
}

func (e *Engine) refreshStatusLocked() {
	keep := map[string]bool{}
	var saved map[string]time.Time
	for _, f := range e.cfg.Kept {
		keep[f.Key()] = true
		if s := e.status[f.Key()]; s != nil {
			// The local folder or the space's name can have changed in the settings.
			s.Local = e.cfg.Local(f)
			if f.Space != nil {
				s.Space = f.Space.Name
			}
		} else {
			s := &FolderStatus{Path: f.Key(), Name: f.DisplayName(), State: StIdle, Local: e.cfg.Local(f)}
			if f.Space != nil {
				s.Space = f.Space.Name
			}
			if saved == nil {
				saved = e.loadLastSuccess()
			}
			s.LastSuccess = saved[f.StateName]
			s.Conflicts = loadConflicts(e.cfg.conflictsPath(f))
			if r := readReason(e.cfg.statePath(f, ".needs-repair")); r != "" {
				s.State, s.Detail = StNeedsRepair, r
			}
			e.status[f.Key()] = s
		}
	}
	for p := range e.status {
		if !keep[p] {
			delete(e.status, p)
		}
	}
	e.updateWatchesLocked()
}

// Run supervises everything until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	e.tick()
	for {
		select {
		case <-ctx.Done():
			e.Shutdown()
			return
		case <-t.C:
			e.tick()
		}
	}
}

func portOpen(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (e *Engine) tunnelOurs() bool {
	return e.tunnel != nil
}

func (e *Engine) tick() {
	e.checkNotifications()
	if !e.authReady() {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.quitting && e.cfgErr == nil {
		e.resumeIfDueLocked(time.Now())
	}
	if !e.quitting && e.cfgErr == nil && e.cfg.UpdateChecks() && e.updates.due() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if st := e.updates.Check(ctx); st.Available {
				e.logLine("update available: %s", st.Latest)
			}
			e.notify()
		}()
	}
	if e.quitting || e.cfgErr != nil || !e.cfg.Configured() {
		return
	}
	e.quotaDueLocked()
	e.srvNotesDueLocked()
	up := true // without a tunnel the server is reached directly
	if e.cfg.Tunnel() {
		open := portOpen(e.cfg.LocalPort)
		if !e.tunnelOurs() && time.Now().After(e.tunnelRetryAt) {
			if open {
				e.message = fmt.Sprintf("Port %d is in use by another program; waiting for it to close.", e.cfg.LocalPort)
				e.tunnelRetryAt = time.Now().Add(30 * time.Second)
			} else {
				e.startTunnelLocked()
			}
		}
		up = e.tunnelOurs() && open
	}
	if e.remountPending && e.mount != nil && !e.remountRequest && time.Now().After(e.remountRetryAt) {
		e.remountRetryAt = time.Now().Add(time.Minute)
		go e.restartDrive()
	}
	if e.cfg.Mounting() && e.mountWanted && up && e.mount == nil && time.Now().After(e.mountRetryAt) {
		e.startMountLocked()
	}
	if !e.timerOn && !e.exclOn && len(e.exclQ) == 0 && !e.cfg.Paused && up && len(e.cfg.Kept) > 0 && time.Now().After(e.nextSyncAt) {
		e.startSyncAllLocked(false)
	}
	if up {
		e.startQueuedLocked() // what waited out a pause or a sign-out
	}
}

func (e *Engine) logFile(name string) *os.File { return openLogFile(name) }

// appLog writes to app.log from code that has no Engine (sign-in, token command).
func appLog(format string, a ...any) {
	if f := openLogFile("app.log"); f != nil {
		fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, a...))
		f.Close()
	}
}

func openLogFile(name string) *os.File {
	_ = os.MkdirAll(logDir(), 0o700)
	p := filepath.Join(logDir(), name)
	if st, err := os.Stat(p); err == nil && st.Size() > 5_000_000 {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil
	}
	return f
}

func (e *Engine) logLine(format string, a ...any) {
	if f := e.logFile("app.log"); f != nil {
		fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, a...))
		f.Close()
	}
}

// envFor is the environment for rclone with these settings.
func envFor(cfg Config) []string {
	env := os.Environ()
	if cfg.RcloneConfig != "" {
		env = append(env, "RCLONE_CONFIG="+expand(cfg.RcloneConfig))
	}
	if cfg.OIDC() {
		// rclone runs this at start and again after a 401; see accessToken in auth.go.
		env = append(env, "RCLONE_WEBDAV_BEARER_TOKEN_COMMAND="+tokenCommand())
	}
	return env
}

// MARK: tunnel

func (e *Engine) startTunnelLocked() {
	args := []string{"-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3",
		"-N", "-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", e.cfg.LocalPort, e.cfg.ServerPort), "--", e.cfg.SSHHost}
	cmd := exec.Command(e.cfg.SSH(), args...)
	hideWindow(cmd)
	if f := e.logFile("tunnel.log"); f != nil {
		defer f.Close()
		cmd.Stdout, cmd.Stderr = f, f
	}
	if err := cmd.Start(); err != nil {
		e.message = "Could not start ssh: " + err.Error()
		e.tunnelRetryAt = time.Now().Add(30 * time.Second)
		return
	}
	e.tunnel = cmd
	done := make(chan struct{})
	e.tunnelDone = done
	e.logLine("tunnel started")
	go func() {
		err := cmd.Wait()
		close(done)
		e.mu.Lock()
		if e.tunnel == cmd {
			e.tunnel = nil
		}
		e.tunnelRetryAt = time.Now().Add(15 * time.Second)
		q := e.quitting
		e.mu.Unlock()
		if !q {
			e.logLine("tunnel exited (%v), retrying in 15 s", err)
		}
		e.notify()
	}()
}

func (e *Engine) waitForTunnel() bool {
	cfg := e.config()
	if !cfg.Tunnel() {
		return true
	}
	for i := 0; i < 20; i++ {
		e.mu.Lock()
		ok, quitting := e.tunnelOurs(), e.quitting
		e.mu.Unlock()
		if quitting {
			return false
		}
		if ok && portOpen(cfg.LocalPort) {
			return true
		}
		time.Sleep(time.Second)
	}
	return false
}

// MARK: drive

// mountTarget is where the drive appears. mountTargetLocked is the same for callers holding e.mu.
func (e *Engine) mountTarget() string       { return expand(e.config().MountPoint) }
func (e *Engine) mountTargetLocked() string { return expand(e.cfg.MountPoint) }

// isDriveLetter is true for a Windows drive letter mount point like "O:".
func isDriveLetter(t string) bool { return driveRe.MatchString(t) }

func driveLetterInUse(t string) string {
	return "Drive letter " + strings.ToUpper(t) + " is already in use — choose another in Settings ▸ Drive"
}

func mountArgs(cfg Config, command, target, cache, goos string) []string {
	args := []string{command, cfg.RemoteSpec(), target,
		"--volname", cfg.VolumeName,
		"--vfs-cache-mode", "full", "--cache-dir", cache,
		"--vfs-cache-max-size", cfg.CacheMaxSize, "--vfs-cache-max-age", cfg.CacheMaxAge,
		"--dir-cache-time", "30s", "--vfs-read-chunk-size", "16M", "--buffer-size", "16M",
		"--transfers", "4", "--checkers", "8", "--low-level-retries", "10",
		"--exclude", ".DS_Store", "--exclude", "._*",
		"--rc", "--rc-addr", fmt.Sprintf("127.0.0.1:%d", cfg.RcPort()),
		"--log-level", "NOTICE"}
	args = append(args, bwLimitArgs(cfg.BwLimitUp, cfg.BwLimitDown)...)
	// WinFsp supports network mode for drive letters only. A folder mount is a fixed disk.
	if goos == "windows" && isDriveLetter(target) {
		args = append(args, "--network-mode")
	}
	return args
}

func (e *Engine) startMountLocked() {
	if p := mountProblem(); p != "" {
		if e.message != p {
			e.logLine("drive: %s", p)
		}
		e.message = p
		e.mountRetryAt = time.Now().Add(time.Minute)
		return
	}
	target := e.mountTargetLocked()
	if isMounted(target) {
		if isDriveLetter(target) {
			// Our drive isn't running, so something else has this letter (a USB stick, a
			// network drive). Windows has no way to take it over: say so instead of retrying silently.
			e.message = driveLetterInUse(target)
			e.mountRetryAt = time.Now().Add(30 * time.Second)
			return
		}
		if foreignMount(target) {
			// The location may be any folder: never unmount someone else's disk.
			e.message = foreignMountPrefix + target + "; choose another drive location in Settings ▸ Drive"
			e.mountRetryAt = time.Now().Add(time.Minute)
			return
		}
		go forceUnmount(target)
		e.mountRetryAt = time.Now().Add(10 * time.Second)
		return
	}
	if strings.HasPrefix(e.message, foreignMountPrefix) || strings.HasPrefix(e.message, "Drive letter ") || strings.HasPrefix(e.message, "The drive needs WinFsp") {
		e.message = ""
	}
	if p := prepareMountPoint(target); p != "" {
		if e.message != p {
			e.logLine("drive: %s", p)
		}
		e.message = p
		e.mountRetryAt = time.Now().Add(time.Minute)
		return
	}
	cache := filepath.Join(appDir(), "vfs-cache")
	_ = os.MkdirAll(cache, 0o700)
	args := mountArgs(e.cfg, mountCommand(), target, cache, runtime.GOOS)
	cmd := exec.Command(e.cfg.Rclone(), args...)
	// The rc login goes in the environment, not the command line, so other users can't read it.
	cmd.Env = append(envFor(e.cfg), "RCLONE_RC_USER="+e.rcUser, "RCLONE_RC_PASS="+e.rcPass)
	hideWindow(cmd)
	if f := e.logFile("drive.log"); f != nil {
		defer f.Close()
		cmd.Stdout, cmd.Stderr = f, f
	}
	if err := cmd.Start(); err != nil {
		e.message = "Could not start rclone: " + err.Error()
		e.mountWanted = false
		return
	}
	e.mount, e.mountStarted, e.unmountRequest = cmd, time.Now(), false
	e.mountedTarget, e.mountedRCPort = target, e.cfg.RcPort()
	done := make(chan struct{})
	e.mountDone = done
	e.logLine("drive mount started at %s", target)
	go func() {
		defer close(done)
		err := cmd.Wait()
		code := 0
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		defer e.notify()
		e.mount = nil
		if e.quitting {
			return
		}
		if e.remountRequest {
			e.remountRequest = false
			e.mountRetryAt = time.Time{}
			e.logLine("drive restarting for new settings")
			return // mountWanted stays: the next tick starts it again
		}
		if e.unmountRequest {
			e.logLine("drive ejected from the menu")
			return
		}
		still := isMounted(target) && !foreignMount(target)
		if !still && code == 0 {
			e.mountWanted = false
			e.mountBackoff = 5 * time.Second
			e.logLine("drive unmounted outside the app; stays off until Connect")
			return
		}
		if time.Since(e.mountStarted) > 5*time.Minute {
			e.mountBackoff = 5 * time.Second
		}
		e.logLine("drive mount exited (%v); retrying in %s", err, e.mountBackoff)
		e.mountRetryAt = time.Now().Add(e.mountBackoff)
		if e.mountBackoff < 5*time.Minute {
			e.mountBackoff *= 2
		}
		if still {
			go forceUnmount(target)
		}
	}()
}

const foreignMountPrefix = "Something else is mounted at "

const driveBusyText = "The drive is in use, so the new drive settings apply once it can restart (close files on the drive)"

// restartDrive stops the drive so the next tick starts it with new settings. If the drive is
// busy it keeps running with the old ones, says so, and tries again every minute.
func (e *Engine) restartDrive() {
	e.mu.Lock()
	m := e.mount
	if m == nil || e.remountRequest || e.quitting {
		e.remountPending = e.remountPending && m != nil
		e.mu.Unlock()
		return
	}
	e.remountRequest = true
	e.mu.Unlock()
	err := e.unmount(m)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil && e.mount == m {
		// Still mounted (busy): it wasn't stopped, so its exit later is not ours.
		e.remountRequest, e.remountPending = false, true
		e.remountRetryAt = time.Now().Add(time.Minute)
		if e.message != driveBusyText {
			e.logLine("drive: couldn't restart for new settings: %v", err)
		}
		e.message = driveBusyText
		return
	}
	e.remountPending = false
	if e.message == driveBusyText {
		e.message = ""
	}
}

// unmount stops the drive: the OS unmount where there is one, else rclone's own quit,
// then waits for rclone to exit. Fails (and leaves rclone running) if the drive is busy.
func (e *Engine) unmount(m *exec.Cmd) error {
	e.mu.Lock()
	if e.mount != m {
		e.mu.Unlock()
		return nil
	}
	target, port, done := e.mountedTarget, e.mountedRCPort, e.mountDone
	e.mu.Unlock()
	err := unmountOS(target)
	if err == errNoOSUnmount {
		_, err = e.rcAt(port, "core/quit", 15*time.Second)
	}
	if err != nil {
		return err
	}
	select {
	case <-done:
		return nil
	case <-time.After(15 * time.Second):
		return errors.New("rclone did not exit after unmount")
	}
}

// PendingUploads returns files written to the drive that aren't uploaded yet (-1 if unknown).
func (e *Engine) PendingUploads() int {
	e.mu.Lock()
	running := e.mount != nil
	e.mu.Unlock()
	if !running {
		return 0
	}
	out, err := e.rc("vfs/stats", 10*time.Second)
	if err != nil {
		return -1
	}
	var v struct {
		DiskCache *struct {
			UploadsInProgress int `json:"uploadsInProgress"`
			UploadsQueued     int `json:"uploadsQueued"`
		} `json:"diskCache"`
	}
	if json.Unmarshal(out, &v) != nil || v.DiskCache == nil {
		return -1
	}
	return v.DiskCache.UploadsInProgress + v.DiskCache.UploadsQueued
}

// rc calls the drive's rclone remote control (127.0.0.1 only, with this run's login).
func (e *Engine) rc(method string, timeout time.Duration) ([]byte, error) {
	e.mu.Lock()
	port := e.mountedRCPort
	if port == 0 {
		port = e.cfg.RcPort()
	}
	e.mu.Unlock()
	return e.rcAt(port, method, timeout)
}

func (e *Engine) rcAt(port int, method string, timeout time.Duration) ([]byte, error) {
	user, pass := e.rcUser, e.rcPass
	req, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/%s", port, method), strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(user, pass)
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rclone rc %s: %s", method, resp.Status)
	}
	return body, nil
}

func (e *Engine) Connect() {
	e.mu.Lock()
	e.mountWanted, e.mountRetryAt = true, time.Time{}
	e.mu.Unlock()
	e.tick()
}

// Eject unmounts the drive. It refuses while uploads are pending or files are open.
func (e *Engine) Eject() error {
	if n := e.PendingUploads(); n > 0 {
		return fmt.Errorf("%d file(s) are still uploading; try again in a moment", n)
	}
	e.mu.Lock()
	m := e.mount
	e.unmountRequest = true
	e.mu.Unlock()
	if m == nil {
		return nil
	}
	if err := e.unmount(m); err != nil {
		e.mu.Lock()
		e.unmountRequest = false
		e.mu.Unlock()
		return fmt.Errorf("the drive is in use; close files using it and try again")
	}
	e.mu.Lock()
	e.mountWanted = false
	e.mu.Unlock()
	return nil
}

// MARK: sync

func (c Config) statePath(f KeptFolder, suffix string) string {
	return filepath.Join(expand(c.StateDir), f.StateName+suffix)
}
func (c Config) workPath(f KeptFolder) string {
	return filepath.Join(expand(c.StateDir), "work", f.StateName)
}
func (c Config) filtersPath(f KeptFolder) string {
	return filepath.Join(expand(c.StateDir), "filters-"+f.StateName+".txt")
}

// stateFile, workDir and filtersFile read the settings themselves: don't call them holding e.mu.
func (e *Engine) stateFile(f KeptFolder, suffix string) string {
	return e.config().statePath(f, suffix)
}
func (e *Engine) workDir(f KeptFolder) string     { return e.config().workPath(f) }
func (e *Engine) filtersFile(f KeptFolder) string { return e.config().filtersPath(f) }

func (e *Engine) needsRepairReason(f KeptFolder) string {
	return readReason(e.stateFile(f, ".needs-repair"))
}

func readReason(file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (e *Engine) setState(f KeptFolder, state, detail string) { e.setStateNet(f, state, detail, false) }

// setStateNet: as setState; transient says a failure looks like a network blip, which isn't
// notified unless the folder's previous run failed too.
func (e *Engine) setStateNet(f KeptFolder, state, detail string, transient bool) {
	e.mu.Lock()
	ok := false
	if e.failStreak == nil {
		e.failStreak = map[string]int{}
	}
	switch state {
	case StFailed:
		e.failStreak[f.Key()]++
	case StOK:
		delete(e.failStreak, f.Key())
	}
	if s := e.status[f.Key()]; s != nil {
		s.State, s.Detail = state, detail
		if state == StBigDeletion {
			s.BlockGen++
		}
		s.Quiet = state == StFailed && transient && e.failStreak[f.Key()] == 1
		if state == StOK {
			s.LastSuccess = time.Now()
			ok = true
		}
	}
	e.mu.Unlock()
	if ok {
		e.saveLastSuccess()
	}
	e.notify()
}

// lastSuccessFile: the caller holds e.mu.
func (e *Engine) lastSuccessFile() string {
	return filepath.Join(expand(e.cfg.StateDir), "last-success.json")
}

// loadLastSuccess reads "last synced" times (stateName -> time), so they survive restarts.
// Same file and format as the macOS app.
func (e *Engine) loadLastSuccess() map[string]time.Time {
	out := map[string]time.Time{}
	b, err := os.ReadFile(e.lastSuccessFile())
	if err != nil {
		return out
	}
	var raw map[string]string
	if json.Unmarshal(b, &raw) != nil {
		return out
	}
	for k, v := range raw {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			out[k] = t
		}
	}
	return out
}

func (e *Engine) saveLastSuccess() {
	e.lastSuccessMu.Lock()
	defer e.lastSuccessMu.Unlock()
	e.mu.Lock()
	raw := map[string]string{}
	for _, f := range e.cfg.Kept {
		if s := e.status[f.Key()]; s != nil && !s.LastSuccess.IsZero() {
			raw[f.StateName] = s.LastSuccess.UTC().Format(time.RFC3339)
		}
	}
	file := e.lastSuccessFile()
	e.mu.Unlock()
	if b, err := json.MarshalIndent(raw, "", "  "); err == nil {
		_ = writePrivateFile(file, b)
	}
}

func (e *Engine) markNeedsRepair(f KeptFolder, reason string) {
	_ = os.WriteFile(e.stateFile(f, ".needs-repair"), []byte(reason), 0o600)
	e.setState(f, StNeedsRepair, reason)
	e.logLine("%s: needs repair: %s", f.Path, reason)
}

// parkDrift marks a folder whose listings keep drifting. It still waits for Repair, but each
// sync interval tries a plain sync (no merge); once that succeeds the folder is fine again.
func (e *Engine) parkDrift(f KeptFolder, reason string) {
	_ = os.WriteFile(e.stateFile(f, ".drift-parked"), nil, 0o600)
	e.markNeedsRepair(f, reason)
}

// SyncNow syncs every kept folder now (not while paused). It reads each folder's repair state
// from disk, so a folder repaired meanwhile isn't skipped because of what the app remembered,
// and it tries a blocked large deletion again (it is blocked again if nothing changed).
func (e *Engine) SyncNow() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.timerOn && !e.exclOn && len(e.exclQ) == 0 && e.cfgErr == nil && e.cfg.Configured() && !e.signedOut && !e.cfg.Paused {
		e.startSyncAllLocked(true)
	}
}

// SyncFolder syncs one kept folder now. An unknown path is an error, and so is any reason it
// can't start (paused, an action running or waiting, no sign-in, broken settings), so the
// caller can say why instead of claiming it started. A timer run in progress doesn't stop it:
// the folder goes ahead of that run's waiting folders.
func (e *Engine) SyncFolder(path string) error {
	f, ok := e.find(path)
	if !ok {
		return fmt.Errorf("%q isn't a kept folder", path)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.cfgErr != nil:
		return settingsBroken(e.cfgErr)
	case !e.cfg.Configured():
		return fmt.Errorf("OpenCloud Bar isn't set up yet")
	case e.signedOut:
		return fmt.Errorf("sign in to OpenCloud first")
	case e.cfg.Paused:
		return fmt.Errorf("syncing is paused; resume it first")
	case e.exclOn || len(e.exclQ) > 0:
		return fmt.Errorf("an action is running or waiting for the running sync; try again when it finishes")
	}
	e.startRunLocked(true, map[string]bool{f.Key(): true})
	return nil
}

func (e *Engine) startSyncAllLocked(manual bool) { e.startRunLocked(manual, nil) }

func (e *Engine) serverTooBusy() string {
	cfg := e.config()
	// The memory check runs over ssh, so it only applies with the tunnel.
	if !cfg.Tunnel() || cfg.MinServerAvailableMiB <= 0 {
		return ""
	}
	out, err := e.run(20*time.Second, nil, cfg.SSH(), "-n", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
		"--", cfg.SSHHost, "grep MemAvailable /proc/meminfo")
	// Look for "MemAvailable:   12345678 kB"; ssh may add warning lines (stdout and stderr are combined).
	// No quotes or $ in the remote command: Windows ssh mangles them.
	var mib int
	var perr error = fmt.Errorf("no MemAvailable line")
	for _, line := range strings.Split(out, "\n") {
		if fs := strings.Fields(line); len(fs) >= 2 && fs[0] == "MemAvailable:" {
			var kb int
			kb, perr = strconv.Atoi(fs[1])
			mib = kb / 1024
			break
		}
	}
	// The value is what matters: ssh on Windows can linger after printing it.
	if perr == nil {
		err = nil
	}
	if err != nil || perr != nil {
		e.logLine("server check failed: %v %v: %s", err, perr, strings.TrimSpace(out))
		e.setMessage("Server unreachable; sync skipped")
		return "server unreachable"
	}
	if mib < cfg.MinServerAvailableMiB {
		e.setMessage(fmt.Sprintf("Server low on memory (%d MiB); sync skipped", mib))
		return "server busy"
	}
	e.setMessage("")
	return ""
}

func (e *Engine) setMessage(m string) {
	e.mu.Lock()
	e.message = m
	e.mu.Unlock()
}

type syncMode int

const (
	modeNormal syncMode = iota
	modeRepair
	modeAllowBigDeletion
	modeDriftRetry // a folder parked after drift: a plain sync, no merge
	// a folder parked because its excludes changed: merges if no deletion would come back
	modeExcludesRecover
)

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// folderRun is one kept folder's paths for a sync.
type folderRun struct {
	cfg                              Config // the settings when the sync started (a copy)
	f                                KeptFolder
	local, work, filters, serverFile string
	marker                           string
	trigger                          string // "timer", "local change" or "server change" (Recent Changes)
}

// syncFolder runs one bisync. It never creates, recreates or resyncs a folder unless this is
// its first sync, the user chose repair, or the listings drifted apart (one automatic merge
// per folder per 24 hours; after that the user decides).
func (e *Engine) syncFolder(f KeptFolder, mode syncMode) (ok bool) {
	e.mu.Lock()
	cfg := e.cfg // this sync's settings: a Reload or settings change meanwhile doesn't touch them
	began := e.live().now()
	trigger := e.ownSyncLocked(f.Key(), true, began)
	e.remoteSyncStartedLocked(f.Key())
	runStart := time.Now()
	defer func() {
		e.mu.Lock()
		e.ownSyncLocked(f.Key(), false, began)
		if e.runTimes == nil {
			e.runTimes = map[string]runTimes{}
		}
		e.noteRunLocked(f, runStart, ok)
		job := e.remoteSyncEndedLocked(f, ok)
		e.mu.Unlock()
		if job != nil {
			go e.remoteBaseline(*job) // the app's own changes are the new baseline
		}
	}()
	if e.active == nil {
		e.active = map[string]*activeRun{}
	}
	e.active[f.Key()] = &activeRun{name: f.DisplayName()}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.active, f.Key())
		delete(e.transfers, f.Key())
		e.mu.Unlock()
	}()
	parkedReason := ""
	if mode == modeDriftRetry || mode == modeExcludesRecover {
		parkedReason = readReason(cfg.statePath(f, ".needs-repair"))
	}
	e.setState(f, StSyncing, "")
	marker := cfg.statePath(f, ".initialised")
	initialised := exists(marker)
	work := cfg.workPath(f)
	// A folder that was empty on both sides at its last good sync has an empty history, which
	// bisync refuses for good ("empty prior Path1 listing"). Nothing was there, so no deletion can
	// be waiting: it merges as on its first sync, again and again until one finishes.
	emptyBefore := initialised && mode == modeNormal && emptyHistory(work)
	first := !initialised || mode == modeRepair || emptyBefore
	local := cfg.Local(f)

	if mode == modeNormal {
		if r := readReason(cfg.statePath(f, ".needs-repair")); r != "" {
			e.setState(f, StNeedsRepair, r)
			return false
		}
	}
	if mode == modeExcludesRecover && (!initialised || !isExcludesReason(parkedReason)) {
		if parkedReason != "" {
			e.setState(f, StNeedsRepair, parkedReason)
		} else {
			e.setState(f, StIdle, "")
		}
		return false
	}
	if mode == modeDriftRetry && (!initialised || parkedReason == "") {
		_ = os.Remove(cfg.statePath(f, ".drift-parked"))
		if parkedReason != "" {
			e.setState(f, StNeedsRepair, parkedReason)
		} else {
			e.setState(f, StIdle, "")
		}
		return false
	}
	// stillParked keeps a parked folder waiting for Repair whatever stopped this try.
	stillParked := func() bool {
		if mode == modeDriftRetry || mode == modeExcludesRecover {
			e.setState(f, StNeedsRepair, parkedReason)
		}
		return false
	}
	if initialised && f.LocalPath == "" && !exists(expand(cfg.LocalRoot)) {
		e.setState(f, StFailed, cfg.LocalRoot+" is missing")
		return stillParked()
	}
	if initialised && !exists(local) {
		e.setState(f, StFailed, missingLocalText(f.DisplayName()))
		return stillParked()
	}
	serverFile := filepath.Join(work, "server.txt")
	if initialised && mode != modeRepair {
		if b, err := os.ReadFile(serverFile); err == nil && string(b) != cfg.ServerIdentityFor(f) {
			e.markNeedsRepair(f, "server or account settings changed")
			return false
		}
	}
	if !e.waitForTunnel() {
		e.setState(f, StFailed, "no connection to server")
		return stillParked()
	}
	if emptyBefore {
		_ = os.Remove(marker)
	}
	if first {
		_ = os.MkdirAll(local, 0o700)
	}
	_ = os.MkdirAll(work, 0o700)
	if !exists(serverFile) {
		_ = os.WriteFile(serverFile, []byte(cfg.ServerIdentityFor(f)), 0o600)
	}
	filters := cfg.filtersPath(f)
	r := folderRun{cfg: cfg, f: f, local: local, work: work, filters: filters, serverFile: serverFile, marker: marker, trigger: trigger}
	nextFilters := filtersText(cfg, f)
	previous, readErr := os.ReadFile(filters)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		e.setState(f, StFailed, "couldn't read the folder's excludes: "+readErr.Error())
		return false
	}
	// A retry for listing drift or an approved delete still uses the filter set that produced
	// its listings. Apply pending excludes on a subsequent normal sync.
	if string(previous) != nextFilters && mode != modeAllowBigDeletion && mode != modeDriftRetry {
		// (Not when an earlier change's merge was cut off: the history isn't the old set's.)
		flushOld := readErr == nil && !first && mode == modeNormal && !exists(cfg.statePath(f, ".filters-upgraded"))
		if flushOld {
			// Finish the old sync first so outstanding deletes reach the other side.
			e.logLine("%s: the excludes changed; syncing once with the old ones first", f.Path)
			if out, err := e.bisync(r, "sync (before the excludes change)"); err != nil {
				e.logLine("%s: keeping the old excludes because the sync didn't finish", f.Path)
				res := classifyBisync(out, errors.Is(err, context.DeadlineExceeded))
				if res.outcome == outcomeFiltersChanged {
					e.markNeedsRepair(f, "the previous excludes no longer match the sync history; choose Repair")
				} else {
					e.syncFailed(r, res, out)
				}
				return false
			}
		}
		if err := writePrivateFile(filters, []byte(nextFilters)); err != nil {
			e.setState(f, StFailed, "couldn't write the folder's excludes: "+err.Error())
			return false
		}
		if flushOld {
			_ = os.WriteFile(cfg.statePath(f, ".filters-upgraded"), nil, 0o600)
			return e.filtersUpgradeMerge(r)
		}
		if readErr == nil && onlyAppFilterChanged(string(previous), nextFilters) {
			_ = os.WriteFile(cfg.statePath(f, ".filters-upgraded"), nil, 0o600)
		}
	}
	if mode == modeExcludesRecover {
		return e.recoverExcludes(r, parkedReason)
	}
	if mode == modeNormal && !first && exists(cfg.statePath(f, ".filters-upgraded")) {
		return e.filtersUpgradeMerge(r) // it was cut off last time; a plain sync would see deletions
	}
	if mode == modeRepair && e.takeRepairKeep(f.Key()) {
		// The user chose to keep the deletions found before: carry them across first, so the
		// merge doesn't bring them back. If that can't be done, nothing is merged.
		if err := e.keepDeletions(r); err != nil {
			e.markNeedsRepair(f, "couldn't keep the deleted files deleted ("+err.Error()+"); choose Repair again")
			return false
		}
	}

	if first {
		kind := "merge (first sync)"
		if mode == modeRepair {
			kind = "merge (repair)"
		} else if emptyBefore {
			kind = kindEmptyBefore
		}
		ok, _ := e.merge(r, kind, "")
		return ok
	}
	var extra []string
	if mode == modeAllowBigDeletion {
		// Check both sides again: an emptied copy (an unplugged disk, a server folder that
		// vanished) must never be "applied" to the other side.
		if localMissingOrEmpty(local) {
			e.setState(f, StFailed, missingLocalText(f.DisplayName()))
			return false
		}
		if problem := e.remoteProblem(cfg, f); problem != "" {
			e.setState(f, StFailed, problem)
			return false
		}
		extra = []string{"--force"}
	}
	out, err := e.bisync(r, "sync", extra...)
	if err == nil {
		if mode == modeDriftRetry {
			e.logLine("%s: syncs again without a merge; no repair needed", f.Path)
		}
		e.syncSucceeded(r)
		return true
	}
	res := classifyBisync(out, err == context.DeadlineExceeded)
	if mode == modeDriftRetry {
		// Still not settled: it keeps waiting for Repair, and the next interval tries again.
		e.logLine("%s: still needs repair (plain sync failed)", f.Path)
		return stillParked()
	}
	if res.outcome != outcomeDrift {
		e.syncFailed(r, res, out)
		return false
	}
	// The two sides' listings disagree. bisync won't continue (and --recover just falls back
	// to listings that disagree the same way); a newer-wins merge brings both sides together.
	auto := cfg.statePath(f, ".auto-merge")
	if !canAutoMerge(auto, time.Now()) {
		e.parkDrift(f, driftReason(res.path, "already merged automatically today; choose Repair"))
		return false
	}
	// The once-a-day limit only holds if it is on disk: no record, no automatic merge.
	if err := recordAutoMerge(auto, time.Now()); err != nil {
		e.logLine("%s: couldn't record the automatic merge (%v); not merging", f.Path, err)
		e.markNeedsRepair(f, driftReason(res.path, "choose Repair"))
		return false
	}
	e.logLine("%s: out of sync (%s); merging automatically, newer copy wins", f.Path, orText(res.path, "listings differ"))
	ok, outcome := e.merge(r, "automatic merge (out of sync)", "the automatic merge didn't settle it; choose Repair")
	if !ok {
		if outcome == outcomeInterrupted {
			_ = os.Remove(auto) // it didn't happen: the next sync may merge
		}
		return false
	}
	e.setMessage(fmt.Sprintf("“%s” was out of sync and was merged automatically (the newer copy of each file was kept; older copies are in the backups)", f.DisplayName()))
	e.mu.Lock()
	e.autoMerged = append(e.autoMerged, f.DisplayName())
	e.mu.Unlock()
	return true
}

// filtersUpgradeMerge is the one merge after the folder's filters changed: an upgrade changed
// the app's own filter line, or the user changed the excludes (Change Excludes, Choose
// Subfolders, the common excludes; the marker is written when the change is applied).
// It is a normal backed-up merge (newer wins, older copies kept) and doesn't count toward the
// daily automatic-merge limit. The marker stays until a merge finishes (syncSucceeded): after one
// that was cut off, a plain sync would take the excluded files for deleted ones. An emptied side
// is never merged into.
func (e *Engine) filtersUpgradeMerge(r folderRun) bool {
	f := r.f
	if localMissingOrEmpty(r.local) {
		e.setState(f, StFailed, missingLocalText(f.DisplayName()))
		return false
	}
	if problem := e.remoteProblem(r.cfg, f); problem != "" {
		e.setState(f, StFailed, problem)
		return false
	}
	e.logLine("%s: the excludes changed; merging once, newer copy wins", f.Path)
	ok, _ := e.merge(r, "merge (excludes changed)", "")
	return ok
}

// filtersText puts the reserved backup rule before user rules, which are first-match. A "!"
// line clears every rule before it, so the rule goes again right after the last one (the Mac
// app writes the same).
func filtersText(cfg Config, f KeptFolder) string {
	user := append(append([]string{}, f.ExtraFilters...), cfg.CommonFilters...)
	lines := []string{backupFilter}
	for i := len(user) - 1; i >= 0; i-- {
		if strings.TrimSpace(user[i]) == "!" {
			lines = append(lines, user[:i+1]...)
			lines, user = append(lines, backupFilter), user[i+1:]
			break
		}
	}
	return strings.Join(append(lines, user...), "\n") + "\n"
}

func orText(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

// merge runs `bisync --resync --resync-mode newer`: for each file the newer copy wins and no
// file is deleted. Every copy a merge overwrites is moved to a dated backup folder first (on
// this computer under the state folder, in OpenCloud under .opencloud-bar-backups).
// --check-sync stays on, so a merge that didn't bring both sides together fails now instead of
// breaking the next sync. Files that change during the merge make that check fail; one more
// pass usually settles them. It also returns how the last run ended.
func (e *Engine) merge(r folderRun, kind, driftNote string) (bool, syncOutcome) {
	if driftNote == "" {
		driftNote = "choose Repair when it's quiet"
	}
	now := time.Now()
	pruneBackups(r.cfg.StateDir, r.f.StateName, now)
	stamp := backupStamp(now)
	for pass := 1; pass <= 2; pass++ {
		// Each pass gets its own backup folder: a file the second pass replaces again must not
		// overwrite the first pass's backup of it.
		passStamp := stamp
		if pass > 1 {
			passStamp = fmt.Sprintf("%s-%d", stamp, pass)
		}
		out, err := e.bisync(r, kind, append([]string{"--resync", "--resync-mode", "newer"}, backupArgs(r.cfg, r.f, passStamp)...)...)
		if err == nil {
			e.syncSucceeded(r)
			return true, outcomeOK
		}
		res := classifyBisync(out, err == context.DeadlineExceeded)
		if res.outcome != outcomeDrift || pass == 2 {
			if res.outcome == outcomeDrift {
				e.parkDrift(r.f, driftReason(res.path, driftNote))
			} else {
				e.syncFailed(r, res, out)
			}
			return false, res.outcome
		}
		e.logLine("%s: files changed during the merge (%s); merging once more", r.f.Path, orText(res.path, "listings differ"))
		kind = "merge (second pass)"
	}
	return false, outcomeFailed
}

// backupArgs sends the copies a merge overwrites to this computer's and OpenCloud's backup folders.
func backupArgs(cfg Config, f KeptFolder, stamp string) []string {
	return []string{"--backup-dir1", localBackupDir(cfg.StateDir, f.StateName, stamp),
		"--backup-dir2", remoteBackupDir(cfg.RemoteFor(f), f.StateName, stamp)} // the folder's own space
}

// syncMaxLock: after a crash or a power cut bisync refuses to run until its old lock expires.
// Two minutes is the least it takes (it renews the lock every minute while it runs); the app
// never runs the same folder twice, so nothing needs a longer one.
const syncMaxLock = "2m"

// partialSuffix ends the name rclone downloads a file under (name.<8 hex digits>.ocb-part) until
// it is complete. Our own, so that one left by a run that was cut off can be told from the
// user's files: it would sync to OpenCloud as a file of its own.
const partialSuffix = ".ocb-part"

var rePartial = regexp.MustCompile(`\.[0-9a-f]{8}\.ocb-part$`)

// removePartials deletes what cut-off downloads left in dir.
func removePartials(dir string) (n int) {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && rePartial.MatchString(d.Name()) && os.Remove(p) == nil {
			n++
		}
		return nil
	})
	return n
}

// bisync runs one rclone bisync for the folder with the common flags plus extra.
func (e *Engine) bisync(r folderRun, kind string, extra ...string) (string, error) {
	// INFO: bisync then says what it copies and deletes, for Recent Changes (changes.go), and
	// a merge's every copy can be checked afterwards.
	args := []string{"bisync", r.local, r.cfg.RemoteFor(r.f) + r.f.Path,
		"--workdir", r.work, "--filters-file", r.filters,
		"--create-empty-src-dirs", "--compare", "size,modtime",
		"--resilient", "--recover", "--max-lock", syncMaxLock, "--max-delete", "25", "--color", "NEVER",
		"--conflict-resolve", "newer", "--conflict-loser", "num",
		"--transfers", strconv.Itoa(r.cfg.syncTransfers()), "--checkers", strconv.Itoa(r.cfg.syncCheckers()), "--log-level", "INFO",
		"--stats", "2s", "--stats-log-level", "NOTICE", // progress for the menu (activity.go)
		"--stats-file-name-length", "0", // whole file names in the Transferring: lines
		"--partial-suffix", partialSuffix}
	args = append(args, bwLimitArgs(r.cfg.BwLimitUp, r.cfg.BwLimitDown)...)
	args = append(args, extra...)
	changes := newChangeCollector()
	key := r.f.Key()
	progress := make(chan struct{}, 1)
	sf := &statsFilter{progress: progress, onLine: changes.line, folder: key, onTransfers: func(list []Transfer) { e.setTransfers(key, list) }, onFiles: func(n int) {
		e.mu.Lock()
		changed := false
		if a := e.active[key]; a != nil && a.files != n {
			a.files, changed = n, true
		}
		e.mu.Unlock()
		if changed {
			e.notify()
		}
	}}
	if lf := newRotatingLog("sync-" + r.f.StateName + ".log"); lf != nil {
		fmt.Fprintf(lf, "\n=== %s %s of %s\n", time.Now().Format(time.RFC3339), kind, r.f.Path)
		defer lf.Close()
		sf.w = lf
	}
	defer sf.Flush()
	e.mu.Lock()
	if a := e.active[key]; a != nil {
		a.files = 0
	}
	e.mu.Unlock()
	unfinished := filepath.Join(r.work, "running")
	if exists(unfinished) { // the last run failed, was ended, or the computer went down
		if n := removePartials(r.local); n > 0 {
			e.logLine("%s: removed %d half-downloaded file(s) that a sync left when it was cut off", r.f.Path, n)
		}
	}
	_ = os.WriteFile(unfinished, nil, 0o600)
	out, err := e.runCommand(r.cfg, syncHardTimeout, syncIdleTimeout, progress, sf, r.cfg.Rclone(), args...)
	if err == nil { // else rclone may have been ended before it could clean up
		_ = os.Remove(unfinished)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errStopped) {
		out += "\ncontext canceled"
	}
	if errors.Is(err, errStopped) || errors.Is(err, context.DeadlineExceeded) {
		// We ended it, and it is gone: its lock (left when it had to be killed) guards nothing.
		locks, _ := filepath.Glob(filepath.Join(r.work, "*.lck"))
		for _, l := range locks {
			_ = os.Remove(l)
		}
		if len(locks) > 0 { // killed, not stopped by itself
			restoreGoodListings(r.work)
		}
	}
	sf.Flush()
	e.setTransfers(key, nil) // the run is over (sf is closed, so nothing re-adds them)
	wrote, over := changes.localWrites()
	e.mu.Lock()
	e.ownWritesLocked(r.f.Key(), wrote, over || kind != "sync") // live sync: the run's own writes
	e.mu.Unlock()
	if err == nil {
		list := changes.result(kind, r.f, time.Now())
		if kind == "sync" {
			for i := range list {
				list[i].Trigger = r.trigger
			}
		}
		addChanges(r.cfg, list)
	}
	return out, err
}

func (e *Engine) syncSucceeded(r folderRun) {
	_ = os.WriteFile(r.marker, nil, 0o600)
	_ = os.Remove(r.cfg.statePath(r.f, ".needs-repair"))
	_ = os.Remove(r.cfg.statePath(r.f, ".drift-parked"))
	_ = os.Remove(r.cfg.statePath(r.f, ".filters-upgraded"))
	_ = os.WriteFile(r.serverFile, []byte(r.cfg.ServerIdentityFor(r.f)), 0o600)
	noteEmpty(r.work)
	keepGoodListings(r.work)
	_ = os.WriteFile(filepath.Join(r.work, localPathFile), []byte(r.local), 0o600)
	e.updateConflicts(r.cfg, r.f)
	e.setState(r.f, StOK, "")
}

// syncFailed shows why a run failed (everything except drift, which the caller handles).
func (e *Engine) syncFailed(r folderRun, res bisyncResult, out string) {
	f := r.f
	switch res.outcome {
	case outcomeSignedOut:
		if r.cfg.OIDC() {
			// The token command said the sign-in is gone; don't show rclone's raw error.
			e.markSignedOut()
			e.setState(f, StFailed, "signed out")
			return
		}
		e.setState(f, StFailed, "rclone couldn't sign in; will retry")
	case outcomeInterrupted:
		e.mu.Lock()
		q := e.quitting
		e.mu.Unlock()
		if res.timeout && !q {
			e.setState(f, StFailed, "timed out; will retry")
		} else {
			e.setState(f, StSkipped, "interrupted; continues with the next sync")
		}
	case outcomeLocked:
		e.setState(f, StSkipped, "the last sync was cut off; it continues in a few minutes")
	case outcomeEmptySide:
		// Never a deletion to allow: rclone wouldn't carry it across, and it may be an unplugged disk.
		text := missingRemoteText
		if res.side == "Path1" {
			text = missingLocalText(f.DisplayName())
		}
		e.setState(f, StFailed, text)
	case outcomeBigChange:
		// An emptied copy isn't a deletion the user made: never offer to apply it to the other side.
		if res.side != "Path2" && localMissingOrEmpty(r.local) {
			e.setState(f, StFailed, missingLocalText(f.DisplayName()))
			return
		}
		if res.side != "Path1" {
			if problem := e.remoteProblem(r.cfg, f); problem != "" {
				e.setState(f, StFailed, problem)
				return
			}
		}
		e.setState(f, StBigDeletion, bigDeletionSide(res.side))
	case outcomeFiltersChanged:
		e.markNeedsRepair(f, "the excludes changed, so the sync history must start over; choose Repair")
	case outcomeNeedsResync:
		if strings.Contains(out, "directory not found") {
			if problem := e.remoteProblem(r.cfg, f); problem != "" {
				e.setState(f, StFailed, problem)
				return
			}
		}
		e.markNeedsRepair(f, "sync history is out of date")
	case outcomeDrift:
		e.parkDrift(f, driftReason(res.path, "choose Repair when it's quiet"))
	default:
		if strings.Contains(out, "directory not found") {
			if problem := e.remoteProblem(r.cfg, f); problem != "" {
				e.setState(f, StFailed, problem)
				return
			}
		}
		if transientNetwork(out) {
			e.setStateNet(f, StFailed, "network problem; will retry (see the sync log)", true)
			return
		}
		e.setState(f, StFailed, "rclone failed; will retry (see the sync log)")
	}
}

// reTransient: rclone errors from a network blip (the next run usually works).
var reTransient = regexp.MustCompile(`(?i)can't assign requested address|connection reset|connection refused|i/o timeout|no such host|TLS handshake timeout|network is unreachable|broken pipe|unexpected EOF|context deadline exceeded|temporary failure in name resolution`)

// transientNetwork: the run's errors are all network trouble.
func transientNetwork(out string) bool {
	if !reTransient.MatchString(out) {
		return false
	}
	for _, l := range strings.Split(out, "\n") { // other errors too: not just a blip
		if strings.Contains(l, "ERROR") && !reTransient.MatchString(l) && !strings.Contains(l, "Bisync aborted") &&
			!strings.Contains(l, "bisync is EXPERIMENTAL") && !strings.Contains(l, "Failed to bisync") && !strings.Contains(l, "error(s) while") {
			return false
		}
	}
	return true
}

// remoteProblem reports an empty or missing remote folder separately from a failed
// check. Only a successful, nonempty listing can authorize a destructive sync.
func (e *Engine) remoteProblem(cfg Config, f KeptFolder) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, cfg.Rclone(), "lsf", "--max-depth", "1", "--exclude", ".DS_Store",
		"--log-level", "ERROR", "--color", "NEVER", cfg.RemoteFor(f)+f.Path)
	cmd.Env = envFor(cfg)
	hideWindow(cmd)
	cmd.WaitDelay = 5 * time.Second
	var listed, failures bytes.Buffer
	cmd.Stdout, cmd.Stderr = &listed, &failures
	done, err := e.startCommand(cmd)
	if err != nil {
		return remoteUncheckedText
	}
	if err := <-done; err != nil || failures.Len() > 0 {
		var exitErr *exec.ExitError
		// rclone exit code 3 means the requested directory was not found.
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 && ctx.Err() == nil {
			return missingRemoteText
		}
		return remoteUncheckedText
	}
	if strings.TrimSpace(listed.String()) == "" {
		return missingRemoteText
	}
	return ""
}

// bigDeletionSide is where the files were deleted, for the folder's detail text.
func bigDeletionSide(side string) string {
	switch side {
	case "Path1":
		return "on this computer"
	case "Path2":
		return "in OpenCloud"
	}
	return ""
}

// child is a running engine command.
type child struct {
	sync        bool // a bisync (Stop Current Sync stops these)
	interrupted bool
}

var interruptChild = interrupt // replaced in tests: on Windows it can only end the program

// interruptLocked asks a child to stop, once: rclone takes a second interrupt as "stop now" and
// skips saving bisync's state. The caller holds e.mu.
func (e *Engine) interruptLocked(cmd *exec.Cmd) {
	if c := e.cmds[cmd]; c != nil && !c.interrupted {
		c.interrupted = true
		interruptChild(cmd)
	}
}

// StopSync stops the running syncs (the menu's Stop Current Sync). The folder's next sync
// carries on from there: on Linux rclone finishes its current file and saves its state, on
// Windows it can only be ended, and goes back to its last good state. The interval's waiting
// folders wait for the next one; a noted change is tried again after the usual gap. False:
// nothing was syncing.
func (e *Engine) StopSync() bool {
	e.mu.Lock()
	n := 0
	for cmd, c := range e.cmds {
		if c.sync {
			e.interruptLocked(cmd)
			n++
		}
	}
	if n > 0 {
		for _, it := range e.work {
			if it.prio {
				e.queueLocked(it.key)
			}
		}
		for key := range e.queued {
			e.waitAgainLocked(key)
		}
		e.work, e.queued = nil, nil
		e.message = stoppingText
	}
	e.mu.Unlock()
	if n > 0 {
		e.logLine("stopping %d running sync(s) from the menu", n)
		e.notify()
	}
	return n > 0
}

// errStopped: the app interrupted this command (Stop Current Sync, Quit).
var errStopped = errors.New("stopped")

const stoppingText = "Stopping the sync…"

// startCommand registers the child before releasing the lock so shutdown can't miss it.
func (e *Engine) startCommand(cmd *exec.Cmd) (<-chan error, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.quitting {
		return nil, context.Canceled
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if e.cmds == nil {
		e.cmds = make(map[*exec.Cmd]*child)
	}
	e.cmds[cmd] = &child{}
	e.workers.Add(1)
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		e.mu.Lock()
		delete(e.cmds, cmd)
		e.mu.Unlock()
		e.workers.Done()
		done <- err
	}()
	return done, nil
}

// run executes an engine command with a wall-clock deadline.
func (e *Engine) run(timeout time.Duration, logTo io.Writer, name string, args ...string) (string, error) {
	return e.runCommand(e.config(), timeout, 0, nil, logTo, name, args...)
}

// runCommand also supports a resettable inactivity deadline for bisync.
func (e *Engine) runCommand(cfg Config, timeout, idle time.Duration, progress <-chan struct{}, logTo io.Writer, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = envFor(cfg)
	hideWindow(cmd)
	// Keep only the head and tail of bisync's output: at INFO it can log a line per file.
	var buf interface {
		io.Writer
		String() string
	} = &bytes.Buffer{}
	if idle > 0 {
		buf = &headTail{}
	}
	var w io.Writer = buf
	if logTo != nil {
		w = io.MultiWriter(buf, logTo)
	}
	cmd.Stdout, cmd.Stderr = w, w
	// Don't wait forever for output pipes left open by other processes.
	cmd.WaitDelay = 5 * time.Second
	done, err := e.startCommand(cmd)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	c := e.cmds[cmd]
	if c != nil {
		c.sync = idle > 0
	}
	e.mu.Unlock()
	hard := time.NewTimer(timeout)
	defer hard.Stop()
	var inactivity *time.Timer
	var idleC <-chan time.Time
	if idle > 0 {
		inactivity = time.NewTimer(idle)
		defer inactivity.Stop()
		idleC = inactivity.C
	}
wait:
	for {
		select {
		case err := <-done:
			e.mu.Lock()
			if err != nil && c != nil && c.interrupted {
				err = errStopped // whatever its output says
			}
			e.mu.Unlock()
			return buf.String(), err
		case <-progress:
			inactivity.Reset(idle)
		case <-hard.C:
			break wait
		case <-idleC:
			break wait
		}
	}
	e.mu.Lock()
	e.interruptLocked(cmd) // bisync can finish the current file and save its state
	e.mu.Unlock()
	select {
	case <-done:
	case <-time.After(commandGrace):
		_ = cmd.Process.Kill()
		<-done
	}
	return buf.String(), context.DeadlineExceeded
}

func (e *Engine) find(path string) (KeptFolder, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range e.cfg.Kept {
		if foldKey(f.Key()) == foldKey(path) {
			return f, true
		}
	}
	return KeptFolder{}, false
}

// changedWhileWaiting is shown when a queued Allow Large Deletion finds the folder different.
const changedWhileWaiting = "The folder changed while waiting; check it again before allowing."

// reportAction shows the result of an action that ran after waiting for the running sync (the
// same way Unkeep's result does): in the status message, and the page and menu refresh.
func (e *Engine) reportAction(msg string) {
	e.setMessage(msg)
	e.notify()
}

// needsRepair: the folder is marked for repair (in its state files or in the status).
func (e *Engine) needsRepair(f KeptFolder) bool {
	if exists(e.stateFile(f, ".needs-repair")) {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.status[f.Key()]
	return s != nil && s.State == StNeedsRepair
}

// Repair merges both sides of a folder that needs it. It runs as the only sync activity; when
// it waits (queued), it looks the folder up again and only runs if it still needs a repair.
func (e *Engine) Repair(path string) (queued bool, err error) { return e.RepairKeeping(path, false) }

// RepairKeeping is Repair; keepDeleted first carries the deletions CheckDeletions found (and
// that are still so) across, so they stay deleted.
func (e *Engine) RepairKeeping(path string, keepDeleted bool) (queued bool, err error) {
	f, ok := e.find(path)
	if !ok {
		return false, fmt.Errorf("%q isn't a kept folder", path)
	}
	key := f.Key()
	noLonger := func(name string) string { return fmt.Sprintf("%q no longer needs a repair.", name) }
	if !e.needsRepair(f) {
		return false, fmt.Errorf("%s", noLonger(f.DisplayName()))
	}
	return e.exclusiveQ(func() {
		cur, ok := e.find(key)
		if !ok {
			e.reportAction(fmt.Sprintf("%q isn't kept any more; nothing was repaired.", f.DisplayName()))
			return
		}
		if !e.needsRepair(cur) {
			e.reportAction(noLonger(cur.DisplayName()))
			return
		}
		// The folder stays marked until the merge is done (syncSucceeded clears the mark). If the
		// repair can't finish (no connection, a quit, a crash), a plain sync must not carry on:
		// it could merge on its own and bring back what the user chose to keep deleted.
		if !exists(e.stateFile(cur, ".needs-repair")) {
			_ = os.WriteFile(e.stateFile(cur, ".needs-repair"), []byte("choose Repair"), 0o600)
		}
		e.mu.Lock()
		if e.repairKeep == nil {
			e.repairKeep = map[string]bool{}
		}
		e.repairKeep[key] = keepDeleted
		e.mu.Unlock()
		if e.syncFolder(cur, modeRepair) {
			// A repair the user chose also resets the daily automatic-merge allowance.
			_ = os.Remove(e.stateFile(cur, ".auto-merge"))
			return
		}
		e.repairUnfinished(cur)
	})
}

// repairUnfinished: a Repair didn't finish. The folder waits for Repair again, and the message
// says why it stopped.
func (e *Engine) repairUnfinished(f KeptFolder) {
	e.mu.Lock()
	why := ""
	if s := e.status[f.Key()]; s != nil && s.State != StNeedsRepair {
		why = s.Detail
	}
	delete(e.repairKeep, f.Key()) // the choice was for this try
	e.mu.Unlock()
	if r := readReason(e.stateFile(f, ".needs-repair")); r != "" {
		e.setState(f, StNeedsRepair, r)
	}
	if why != "" {
		why = strings.TrimSuffix(strings.TrimSuffix(why, "; will retry"), "; continues with the next sync")
		e.reportAction(fmt.Sprintf("Couldn't finish repairing “%s” (%s); choose Repair again", f.DisplayName(), why))
	}
}

// bigDeletionDetail is the blocked-deletion detail the user sees ("on this computer", "in
// OpenCloud", or ""), the block's generation, and whether the folder is blocked for that reason at all.
func (e *Engine) bigDeletionDetail(key string) (string, int, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.status[key]
	if s == nil || s.State != StBigDeletion {
		return "", 0, false
	}
	return s.Detail, s.BlockGen, true
}

// AllowBigDeletion applies a blocked large deletion. It is only offered (and only accepted)
// while the folder is blocked for that reason, never when the server copy is missing. approved
// is what the user saw and agreed to (the detail naming the side) and gen that block's generation; when the action had to wait,
// it runs only if the folder is still blocked for the same thing, else it aborts and says so.
func (e *Engine) AllowBigDeletion(path, approved string, gen int) (queued bool, err error) {
	f, ok := e.find(path)
	if !ok {
		return false, fmt.Errorf("%q isn't a kept folder", path)
	}
	key := f.Key()
	detail, g, blocked := e.bigDeletionDetail(key)
	if !blocked {
		return false, fmt.Errorf("%q has no blocked deletion to apply", f.DisplayName())
	}
	if detail != approved || g != gen {
		return false, fmt.Errorf("%s", changedWhileWaiting)
	}
	return e.exclusiveQ(func() {
		cur, ok := e.find(key)
		if d, g, blocked := e.bigDeletionDetail(key); !ok || !blocked || d != approved || g != gen {
			e.reportAction(changedWhileWaiting)
			return
		}
		e.syncFolder(cur, modeAllowBigDeletion)
	})
}

// SetPaused pauses or resumes syncing of kept folders and remembers it in the settings.
// The drive keeps working. A sync that is already running finishes first.
func (e *Engine) SetPaused(paused bool) error { return e.pause(paused, time.Time{}) }

// PauseUntil pauses syncing until t, then it resumes by itself (the next tick after t).
func (e *Engine) PauseUntil(t time.Time) error { return e.pause(true, t) }

func (e *Engine) pause(paused bool, until time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.setPauseLocked(paused, until)
}

// setPauseLocked is SetPaused with e.mu held. A zero until pauses until the user resumes.
func (e *Engine) setPauseLocked(paused bool, until time.Time) error {
	if e.cfgErr != nil {
		return settingsBroken(e.cfgErr)
	}
	want := ""
	if paused && !until.IsZero() {
		want = until.Format(time.RFC3339)
	}
	if e.cfg.Paused == paused && e.cfg.PausedUntil == want {
		return nil
	}
	// Only "paused" and "pausedUntil" change in the file; everything else stays as it is there.
	if _, err := editConfig(func(raw map[string]json.RawMessage) error {
		if paused {
			raw["paused"] = mustJSON(true)
		} else {
			delete(raw, "paused") // the default, as the macOS app writes it
		}
		if want != "" {
			raw["pausedUntil"] = mustJSON(want)
		} else {
			delete(raw, "pausedUntil")
		}
		return nil
	}); err != nil {
		return err
	}
	cfg := e.cfg
	cfg.Paused, cfg.PausedUntil = paused, want
	e.cfg = cfg
	if !paused {
		e.nextSyncAt = time.Time{} // sync right away
	}
	go e.notify()
	return nil
}

// resumeIfDueLocked ends a timed pause whose time has come. A clock set back only keeps the
// pause longer; set forward, it ends early, which is harmless.
func (e *Engine) resumeIfDueLocked(now time.Time) {
	if !e.cfg.Paused || e.cfg.PausedUntil == "" {
		return
	}
	end := e.cfg.pauseEnd()
	if end.IsZero() || now.Before(end) {
		return // not due (an unreadable time never resumes by itself: Resume does)
	}
	if err := e.setPauseLocked(false, time.Time{}); err == nil {
		e.logLine("the pause ended; syncing resumed")
	}
}

// nextMorning is the next 08:00 local time after now (the "until tomorrow" pause).
func nextMorning(now time.Time) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), 8, 0, 0, 0, now.Location())
	if !t.After(now) {
		t = time.Date(now.Year(), now.Month(), now.Day()+1, 8, 0, 0, 0, now.Location())
	}
	return t
}

// pauseClock shows when a pause ends: "14:30" today, "Wed 08:00" on another day (local time).
func pauseClock(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("Mon 15:04")
}

// pauseFor reads the CLI's --for value: a Go duration like 1h or 90m, positive, at most 30 days.
func pauseFor(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q isn't a length of time (examples: 30m, 1h, 8h)", s)
	}
	return d, checkPauseLength(d)
}

// checkPauseLength: a timed pause is 1 minute to 30 days (the CLI and the settings page).
func checkPauseLength(d time.Duration) error {
	if d < time.Minute {
		return fmt.Errorf("pause for at least a minute")
	}
	if d > 30*24*time.Hour {
		return fmt.Errorf("pause for at most 30 days (720h); use pause without --for to wait until you resume")
	}
	return nil
}

// CheckForUpdates asks GitHub now (the menu's Check for Updates…).
func (e *Engine) CheckForUpdates(ctx context.Context) UpdateState {
	st := e.updates.Check(ctx)
	e.notify()
	return st
}

// Keep adds a kept folder. localPath is optional (absolute).
func (e *Engine) Keep(path, localPath string) error { return e.keepIn(nil, path, localPath) }

// keepIn adds a kept folder in space (nil: the personal space).
func (e *Engine) keepIn(space *SpaceRef, path, localPath string) error {
	path = normalizeKeptPath(path)
	if p := newPathProblem(path); p != "" {
		return fmt.Errorf("%s", p)
	}
	sid := ""
	if space != nil {
		sid = space.ID
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfgErr != nil {
		return settingsBroken(e.cfgErr)
	}
	for _, g := range e.cfg.Kept {
		if g.spaceID() == sid && overlaps(path, g.Path) {
			return fmt.Errorf("%q overlaps %q, which is already kept", path, g.Path)
		}
	}
	f := KeptFolder{Path: path, StateName: makeStateNameIn(sid, path), LocalPath: localPath, Space: space}
	// Add one entry to the file's kept list; the other entries (and their keys this version
	// doesn't know) stay as they are.
	next, err := editConfig(func(raw map[string]json.RawMessage) error {
		kept, err := rawKept(raw)
		if err != nil {
			return err
		}
		taken := map[string]bool{}
		for _, g := range e.cfg.Kept {
			taken[g.StateName] = true
		}
		for _, k := range kept {
			if p := rawString(k, "path"); rawSpaceID(k) == sid && overlaps(path, p) {
				return fmt.Errorf("%q overlaps %q, which is already kept", path, p)
			}
			taken[rawString(k, "stateName")] = true
		}
		for taken[f.StateName] {
			f.StateName += "x"
		}
		var entry map[string]json.RawMessage
		_ = json.Unmarshal(mustJSON(f), &entry)
		raw["kept"] = mustJSON(append(kept, entry))
		return nil
	})
	if err != nil {
		return err
	}
	cfg := e.cfg
	cfg.Kept = next.Kept
	e.cfg = cfg
	e.refreshStatusLocked()
	if e.syncing {
		// Keeping doesn't wait for a running sync: the new folder starts in a free lane, or
		// right after a running sync.
		e.queueLocked(f.Key())
		if e.lanes >= e.cfg.Parallel() || e.exclOn || len(e.exclQ) > 0 {
			if s := e.status[f.Key()]; s != nil {
				s.Detail = "starts when the running sync finishes"
			}
		}
		e.startQueuedLocked()
	} else {
		e.nextSyncAt = time.Time{}
	}
	return nil
}

// UnsyncedCount is the number of local files the filters exclude (-1 if unknown).
func (e *Engine) UnsyncedCount(path string) int {
	f, ok := e.find(path)
	if !ok || !exists(e.filtersFile(f)) {
		return -1
	}
	cfg := e.config()
	local := cfg.Local(f)
	var all string
	var err1 error
	var wg sync.WaitGroup
	wg.Go(func() { all, err1 = e.run(5*time.Minute, nil, cfg.Rclone(), "lsf", "-R", "--files-only", local) })
	synced, err2 := e.run(5*time.Minute, nil, cfg.Rclone(), "lsf", "-R", "--files-only", "--filter-from", cfg.filtersPath(f), local)
	wg.Wait()
	if err1 != nil || err2 != nil {
		return -1
	}
	lines := func(out string) int {
		if out = strings.TrimSuffix(out, "\n"); out == "" {
			return 0
		}
		return strings.Count(out, "\n") + 1
	}
	return max(0, lines(all)-lines(synced))
}

// stuck: the folder can't sync until the user decides something, or a side of it is gone.
func (e *Engine) stuck(f KeptFolder) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.status[f.Key()]
	return s != nil && (s.State == StNeedsRepair || s.State == StBigDeletion ||
		s.State == StFailed && (s.Detail == missingRemoteText || s.Detail == missingLocalText(f.DisplayName())))
}

// Unkeep does a final sync, then moves the local copy to the trash (or a holding folder). A
// folder that is stuck can't sync first: its copy stays where it is.
func (e *Engine) Unkeep(path string, result func(error)) (queued bool, err error) {
	f, ok := e.find(path)
	if !ok {
		return false, fmt.Errorf("%q isn't a kept folder", path)
	}
	e.mu.Lock()
	bad := e.cfgErr
	e.mu.Unlock()
	if bad != nil {
		return false, settingsBroken(bad)
	}
	return e.exclusiveQ(func() {
		cfg := e.config()
		local := cfg.Local(f)
		move := !localMissingOrEmpty(local)
		leave := false // the copy stays where it is
		if move && !e.syncFolder(f, modeNormal) {
			if !e.stuck(f) {
				result(fmt.Errorf("couldn't sync %q; nothing was removed", f.DisplayName()))
				return
			}
			move, leave = false, true
		}
		e.mu.Lock()
		// Remove just this entry from the file's kept list.
		next, err := editConfig(func(raw map[string]json.RawMessage) error {
			kept, err := rawKept(raw)
			if err != nil {
				return err
			}
			rest := []map[string]json.RawMessage{}
			for _, k := range kept {
				if foldKey(rawKey(k)) != foldKey(f.Key()) {
					rest = append(rest, k)
				}
			}
			raw["kept"] = mustJSON(rest)
			return nil
		})
		if err == nil {
			cfg := e.cfg
			cfg.Kept = next.Kept
			e.cfg = cfg
			e.refreshStatusLocked()
		}
		e.mu.Unlock()
		if err != nil {
			result(err)
			return
		}
		_ = os.RemoveAll(cfg.workPath(f))
		e.remoteForget(f) // before its .server-etag goes: a check finishing later doesn't write it
		for _, suffix := range []string{".initialised", ".needs-repair", ".auto-merge", ".drift-parked", ".filters-upgraded", ".server-etag", ".conflicts.json"} {
			_ = os.Remove(cfg.statePath(f, suffix))
		}
		_ = os.Remove(cfg.filtersPath(f))
		_ = os.Remove(cfg.filtersPath(f) + ".md5") // rclone's
		forgetChanges(cfg, f.Key())
		if leave {
			result(fmt.Errorf("Stopped keeping %q; its files stay at %s, because they couldn't be synced first", f.DisplayName(), local))
			return
		}
		if move {
			if err := moveToTrash(local); err != nil {
				result(fmt.Errorf("stopped keeping %q, but couldn't move its local copy to %s: %w", f.DisplayName(), trashName(), err))
				return
			}
		} else {
			e.logLine("%s: local copy is missing or empty; stopped keeping it without a final sync", f.Path)
		}
		e.notify()
		result(nil)
	})
}

// errSyncRunning: Reload waits for the running syncs; reloadWhenIdle applies the settings then.
var errSyncRunning = errors.New("a sync is running; reload when it finishes")

func (e *Engine) Reload() error {
	e.mu.Lock()
	busy := e.syncing
	e.mu.Unlock()
	if busy {
		return errSyncRunning
	}
	cfg, err := loadConfig()
	if err != nil {
		e.mu.Lock()
		e.cfgErr = err
		e.mu.Unlock()
		return err
	}
	out := cfg.OIDC() && cfg.Configured() && !haveCredentials(cfg) // keyring access: not under the lock
	e.mu.Lock()
	if e.quitting {
		e.mu.Unlock()
		return context.Canceled
	}
	if e.syncing {
		e.mu.Unlock()
		return errSyncRunning
	}
	reconnect := cfg.SSHHost != e.cfg.SSHHost || cfg.LocalPort != e.cfg.LocalPort || cfg.ServerPort != e.cfg.ServerPort ||
		cfg.DavPath != e.cfg.DavPath || cfg.RcloneRemote != e.cfg.RcloneRemote || cfg.MountPoint != e.cfg.MountPoint ||
		cfg.ServerURL != e.cfg.ServerURL || cfg.AuthMode() != e.cfg.AuthMode() || cfg.Tunnel() != e.cfg.Tunnel()
	remount := cfg.BwLimitUp != e.cfg.BwLimitUp || cfg.BwLimitDown != e.cfg.BwLimitDown ||
		cfg.CacheMaxSize != e.cfg.CacheMaxSize || cfg.CacheMaxAge != e.cfg.CacheMaxAge || cfg.VolumeName != e.cfg.VolumeName
	mountingChanged := cfg.Mounting() != e.cfg.Mounting()
	if mountingChanged {
		e.mountWanted = cfg.Mounting()
		e.mountRetryAt = time.Time{}
	}
	if cfg.ServerURL != e.cfg.ServerURL || out != e.signedOut {
		e.noteAuthResultLocked(nil, time.Time{})
	}
	// Folders whose excludes changed (their own, or the common ones): rclone will want their
	// sync started over. That is one automatic backed-up merge, right away, not a Repair.
	var refiltered []KeptFolder
	if e.cfgErr == nil {
		for _, f := range cfg.Kept {
			for _, old := range e.cfg.Kept {
				if old.Key() == f.Key() && filtersText(e.cfg, old) != filtersText(cfg, f) {
					refiltered = append(refiltered, f)
				}
			}
		}
	}
	wasOut := e.signedOut
	if id := quotaIdentity(cfg); wasOut || out || cfg.ServerURL != e.cfg.ServerURL || id != e.quotaID {
		// Signed out or in, another server or account: the old quota (and what was warned
		// about) isn't this one's.
		e.quotaID = id
		e.resetQuotaLocked(e.cfg, cfg)
	}
	if e.cfgErr == nil && !e.cfg.ServerNotesOn() && cfg.ServerNotesOn() {
		// "Show OpenCloud notifications" turned on: nothing was polled while it was off, so
		// what piled up isn't news. The next fetch only records (no flood).
		e.resetSrvNotesLocked(e.cfg, cfg)
	}
	e.cfg, e.cfgErr = cfg, nil
	e.signedOut = out
	if out {
		reconnect = true // signed out: stop the drive and tunnel
		e.message = signedOutMessage
	} else if wasOut {
		// Just signed in: start right away instead of waiting out old retry timers.
		e.message, e.authRetryAt, e.tunnelRetryAt, e.mountRetryAt, e.nextSyncAt = "", time.Time{}, time.Time{}, time.Time{}, time.Time{}
	}
	e.refreshStatusLocked()
	for _, f := range refiltered {
		e.queueLocked(f.Key())
	}
	if !reconnect {
		e.startQueuedLocked()
	}
	m, t := e.mount, e.tunnel
	e.mu.Unlock()
	if (remount || mountingChanged || reconnect) && m != nil {
		e.restartDrive()
	}
	if reconnect && t != nil && t.Process != nil {
		_ = t.Process.Kill()
	}
	e.notify()
	return nil
}

// Shutdown lets running syncs save their state, then unmounts the drive and closes the tunnel.
func (e *Engine) Shutdown() { e.shutdown(shutdownGrace) }

func (e *Engine) shutdown(grace time.Duration) {
	e.mu.Lock()
	if done := e.shutdownDone; done != nil {
		e.mu.Unlock()
		<-done
		return
	}
	e.quitting = true
	e.shutdownDone = make(chan struct{})
	defer close(e.shutdownDone)
	e.stopWatchesLocked()
	var cs []*exec.Cmd
	for c := range e.cmds {
		cs = append(cs, c)
		e.interruptLocked(c)
	}
	e.work, e.queued, e.exclQ = nil, nil, nil
	m, md, t, td := e.mount, e.mountDone, e.tunnel, e.tunnelDone
	e.mu.Unlock()

	done := make(chan struct{})
	go func() {
		e.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		for _, c := range cs {
			_ = c.Process.Kill()
		}
		<-done
	}
	if m != nil && m.Process != nil {
		if err := e.unmount(m); err != nil {
			_ = m.Process.Kill()
		}
		<-md
	}
	if t != nil && t.Process != nil {
		_ = t.Process.Kill()
		<-td
	}
	e.logLine("stopped")
}

func (e *Engine) Status() Status {
	e.mu.Lock()
	cfg := e.cfg
	tunnelOurs := e.tunnelOurs()
	mountTarget := e.mountTargetLocked()
	st := Status{Message: e.message, Syncing: e.syncing, DriveWanted: e.mountWanted && cfg.Mounting()}
	st.UseTunnel, st.SignedOut = cfg.Tunnel(), cfg.OIDC() && e.signedOut
	st.Paused = e.cfg.Paused
	if st.Paused && !e.cfg.pauseEnd().IsZero() {
		st.PausedUntil = e.cfg.PausedUntil
	}
	st.Update = e.updates.State()
	if e.quotaShown != nil && e.cfg.OIDC() && !e.signedOut {
		q := *e.quotaShown
		st.Storage = &q
	}
	if e.cfgErr != nil {
		st.ConfigError = e.cfgErr.Error()
	}
	var oldest time.Time
	all := true
	var problems []FolderStatus
	for _, f := range e.cfg.Kept {
		s := e.status[f.Key()]
		if s == nil {
			continue
		}
		st.Folders = append(st.Folders, *s)
		if needsAttention(s.State) {
			problems = append(problems, *s)
		}
		if s.LastSuccess.IsZero() {
			all = false
		} else if oldest.IsZero() || s.LastSuccess.Before(oldest) {
			oldest = s.LastSuccess
		}
	}
	var activity string
	if st.Syncing {
		activity = e.activitySummaryLocked()
	}
	e.mu.Unlock()

	st.TunnelUp = !st.UseTunnel || (tunnelOurs && portOpen(cfg.LocalPort))
	st.DriveMounted = cfg.Mounting() && isMounted(mountTarget)
	st.Conflicts = conflictCount(st.Folders)
	switch {
	case st.ConfigError != "":
		st.Summary = st.ConfigError
	case !cfg.Configured():
		st.Summary = "Not set up: choose Set Up / Sign In…"
	case st.SignedOut:
		st.Summary = signedOutMessage
	case st.Syncing:
		st.Summary = activity
	case len(problems) > 0:
		st.Summary = attentionSummary(problems)
	case st.Paused:
		st.Summary = "Paused"
		if end := cfg.pauseEnd(); st.PausedUntil != "" {
			st.Summary += " until " + pauseClock(end, time.Now())
		}
		if !oldest.IsZero() {
			st.Summary += " · synced " + ago(oldest)
		}
	case len(cfg.Kept) > 0 && all:
		st.Summary = "Up to date · synced " + ago(oldest)
	case !st.TunnelUp:
		st.Summary = "Connecting to server…"
	case len(cfg.Kept) == 0:
		st.Summary = "Nothing kept on this computer"
	default:
		st.Summary = "Waiting for first sync"
	}
	if st.Conflicts > 0 && st.ConfigError == "" && !st.Syncing {
		st.Summary += " · " + conflictsText(st.Conflicts)
	}
	return st
}

func needsAttention(state string) bool {
	return state == StFailed || state == StNeedsRepair || state == StBigDeletion
}

// attentionReason says in a few words what is wrong with a folder.
func attentionReason(f FolderStatus) string {
	switch f.State {
	case StNeedsRepair:
		if f.Detail != "" {
			return "needs repair: " + f.Detail
		}
		return "needs repair"
	case StBigDeletion:
		if f.Detail != "" {
			return "large deletion blocked (" + f.Detail + ")"
		}
		return "large deletion blocked"
	case StFailed:
		if f.Detail != "" {
			return "sync failed: " + f.Detail
		}
		return "sync failed"
	}
	return ""
}

// attentionSummary is the menu's first line when folders need the user: which one and why.
func attentionSummary(problems []FolderStatus) string {
	s := "“" + problems[0].Name + "” " + attentionReason(problems[0])
	if n := len(problems) - 1; n == 1 {
		s += " (and 1 more folder)"
	} else if n > 1 {
		s += fmt.Sprintf(" (and %d more folders)", n)
	}
	return s
}

func ago(t time.Time) string { return agoAt(t, time.Now()) }

// agoAt is "just now", "5 min ago", "3 h ago" or "2 days ago" (same wording as the macOS app).
func agoAt(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

func init() { log.SetFlags(0) }

// settingsBroken refuses a change while config.json couldn't be loaded: writing then could
// replace the user's settings (kept folders included) with defaults.
func settingsBroken(err error) error {
	return fmt.Errorf("the settings file has a problem (%v); fix or remove %s first, then reload the settings", err, configFile())
}

// startReaped starts a helper (a file manager, a browser opener) and waits for it in the
// background so it doesn't linger as a zombie.
func startReaped(c *exec.Cmd) error {
	if err := c.Start(); err != nil {
		return err
	}
	go func() { _ = c.Wait() }()
	return nil
}
