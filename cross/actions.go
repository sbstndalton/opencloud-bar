package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Actions shared by the tray menu and the settings page. Nothing here needs the systray library.

// The browser sign-in that waits now; a new one replaces it (its tab may have been closed).
var (
	signInMu     sync.Mutex
	signInCancel context.CancelFunc
	signInN      int
)

// beginSignIn cancels the attempt that waits, if any. current says whether this attempt is
// still the newest.
func beginSignIn() (ctx context.Context, current func() bool, end func()) {
	ctx, cancel := context.WithTimeout(context.Background(), loginTimeout+time.Minute)
	signInMu.Lock()
	defer signInMu.Unlock()
	if signInCancel != nil {
		signInCancel()
	}
	signInCancel = cancel
	signInN++
	n := signInN
	return ctx, func() bool {
		signInMu.Lock()
		defer signInMu.Unlock()
		return n == signInN
	}, cancel
}

// setUpAndSignIn asks for the server address, signs in with the browser, then offers to keep a folder.
func setUpAndSignIn(e *Engine) {
	if !hasDialogs() {
		noDialogs(e, "account", "To sign in, open Settings ▸ Account, type your server address and choose Sign In.")
		return
	}
	e.mu.Lock()
	def := e.cfg.ServerURL
	e.mu.Unlock()
	addr, ok := dialogEntry("Set Up OpenCloud Bar", "Your OpenCloud server address, for example https://cloud.example.com", def)
	if !ok || addr == "" {
		return
	}
	signInWith(e, addr)
}

// noDialogsText is shown on Linux without zenity, which the dialogs need.
const noDialogsText = "OpenCloud Bar shows its dialogs with zenity, which isn't installed (for example: sudo apt install zenity). "

// noDialogs explains that dialogs can't be shown and opens the settings page, which does the
// same job without them.
func noDialogs(e *Engine, section, how string) {
	e.setMessage("Install zenity for dialogs, or use the settings page")
	e.notify()
	appLog("no dialog tool (zenity); opening the settings page instead")
	_ = desktopNotify("OpenCloud Bar", noDialogsText+how)
	openSettings(section)
}

// signInWith signs in to addr with the browser, then offers to keep a folder.
func signInWith(e *Engine, addr string) {
	ctx, current, end := beginSignIn()
	defer end()
	e.setMessage("Waiting for you to sign in in the browser…")
	e.notify()
	user, err := signIn(ctx, addr, nil)
	if err != nil && !current() {
		return // Sign In was chosen again; that attempt goes on
	}
	e.setMessage("")
	if err != nil {
		e.notify()
		dialogAlert("Sign-in failed", sentence(err))
		return
	}
	was := e.config().ServerURL
	waits, err := e.reloadOrWait()
	if waits {
		if now, err := loadConfig(); err == nil && was != "" && now.ServerURL != was {
			e.StopSync() // it would go on at the old server, with the new one's sign-in
		}
		e.setMessage("Signed in as " + user + takesEffectLater)
		e.notify()
		return
	}
	if err != nil {
		dialogAlert("OpenCloud Bar", "Signed in as "+user+", but the new settings couldn't be applied yet: "+err.Error())
		return
	}
	if !hasDialogs() {
		e.setMessage("Signed in as " + user + ". Keep a folder in Settings ▸ Folders.")
		e.notify()
		return
	}
	if !dialogConfirm("Signed in as "+user, "OpenCloud Bar is connecting. Choose a folder from OpenCloud to keep on this computer now?", "Keep a Folder…") {
		return
	}
	// The folder picker browses the drive, which needs a moment to mount.
	for i := 0; i < 30 && !e.Status().DriveMounted && e.config().Mounting(); i++ {
		time.Sleep(time.Second)
	}
	pickAndKeep(e)
}

// openDriveFolder opens the drive in the file manager, connecting it first if needed. Never the
// empty folder it is mounted on: a file saved there would go nowhere.
func openDriveFolder(e *Engine) {
	if !e.Status().DriveMounted {
		e.Connect()
		for i := 0; i < 80 && !e.Status().DriveMounted; i++ {
			time.Sleep(250 * time.Millisecond)
		}
		if !e.Status().DriveMounted {
			dialogAlert("The OpenCloud drive isn't connected yet", "It keeps trying to connect. The menu says why it can't, or shows Eject Drive when it is ready.")
			return
		}
	}
	openPath(e.mountTarget())
}

func pickAndKeep(e *Engine) {
	if !hasDialogs() {
		noDialogs(e, "folders", "To keep a folder, type its path under Folders ▸ “Keep a folder by typing its path”.")
		return
	}
	st := e.Status()
	target := e.mountTarget()
	if !st.DriveMounted {
		dialogAlert("Connect the OpenCloud drive first", "Folders are chosen from the drive. Choose Connect Drive, then try again.")
		return
	}
	picked, ok := dialogPickFolder(target, "Choose a folder in OpenCloud to keep on this computer")
	if !ok {
		return
	}
	rel, err := resolveDriveRel(target, picked)
	if err != nil {
		title, text := driveRelMessage(err, target, picked)
		dialogAlert(title, text)
		return
	}
	keepWithDialogs(e, rel)
}

func alertErr(err error) {
	if err != nil {
		dialogAlert("OpenCloud Bar", sentence(err))
	}
}

// folderLabel is a folder's line in the tray's Kept Folders menu: why it needs attention, or
// when it last synced.
func folderLabel(f FolderStatus) string {
	return folderLabelAt(f, time.Now())
}

func folderLabelAt(f FolderStatus, now time.Time) string {
	name := f.Name
	if f.Space != "" {
		name += " (" + f.Space + ")"
	}
	switch f.State { // short: the full reason is the item's tooltip and the menu's first line
	case StNeedsRepair:
		return "⚠ " + name + " — needs repair"
	case StBigDeletion:
		return "⚠ " + name + " — large deletion blocked"
	case StFailed:
		if f.Detail == missingRemoteText {
			return "⚠ " + name + " — missing or empty in OpenCloud"
		}
		return "⚠ " + name + " — sync failed"
	}
	switch f.State {
	case StSyncing:
		return name + " — syncing…"
	case StSkipped:
		s := name + " — skipped"
		if f.Detail != "" {
			s += " (" + f.Detail + ")"
		}
		return s
	}
	if n := len(f.Conflicts); n > 0 {
		return "⚠ " + name + " — " + conflictsText(n)
	}
	if !f.LastSuccess.IsZero() {
		return name + " — synced " + agoAt(f.LastSuccess, now)
	}
	return name + " — waiting for first sync"
}

// confirmUploads asks before quitting or signing out while files may still be uploading.
// It fails closed: an unknown count asks too.
func confirmUploads(e *Engine, button string) bool {
	n := e.PendingUploads()
	if n != 0 && !hasDialogs() {
		// No way to ask (Linux without zenity): keep running, and say how to go ahead anyway.
		what := "Files written to the OpenCloud drive may still be uploading"
		if n > 0 {
			what = fmt.Sprintf("%d file(s) written to the OpenCloud drive haven't finished uploading", n)
		}
		text := what + ", so OpenCloud Bar keeps running. To " + strings.ToLower(strings.TrimSuffix(button, " Anyway")) + " anyway, run: opencloud-bar " + forceCommand(button)
		e.setMessage(what + "; still running")
		e.notify()
		appLog("%s", text)
		_ = desktopNotify("OpenCloud Bar", text)
		return false
	}
	switch {
	case n > 0:
		return dialogConfirm("Files are still uploading",
			fmt.Sprintf("%d file(s) written to the OpenCloud drive haven't finished uploading. They upload the next time OpenCloud Bar runs.", n), button)
	case n < 0:
		return dialogConfirm("Uploads couldn't be checked",
			"OpenCloud Bar couldn't check whether files written to the OpenCloud drive have finished uploading. Anything not uploaded yet uploads the next time OpenCloud Bar runs.", button)
	}
	return true
}

// forceCommand is the command line that does button's action without asking.
func forceCommand(button string) string {
	if strings.HasPrefix(button, "Sign Out") {
		return "logout --force"
	}
	return "quit --force"
}

// checkUpdatesNow is the menu's Check for Updates…: always says what it found.
func checkUpdatesNow(e *Engine) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	u := e.CheckForUpdates(ctx)
	switch {
	case u.Checking: // the daily check runs right now
		dialogAlert("Checking for updates", "A check is running already. If there is a newer version, the menu shows it in a moment.")
	case u.Error != "":
		dialogAlert("Couldn't check for updates", u.Error)
	case u.Available:
		if dialogConfirm("OpenCloud Bar "+u.Latest+" is available", "You have "+u.Running+". Open the release page to download it?", "Open Release Page") {
			openRelease(u)
		}
	case u.DevBuild:
		dialogAlert("Development build", "This is a development build ("+u.Running+"), so it isn't compared with releases. The latest release is "+u.Latest+".")
	default:
		dialogAlert("OpenCloud Bar is up to date", "You have "+u.Running+", the latest release.")
	}
}

func openRelease(u UpdateState) {
	link := u.URL
	if !strings.HasPrefix(link, releasesPagePrefix) {
		link = releasesPagePrefix + "latest"
	}
	if err := openURL(link); err != nil {
		dialogAlert("OpenCloud Bar", "Open this page in your browser: "+link)
	}
}

// stopNow is Stop Current Sync from the page or the command line.
func stopNow(e *Engine) error {
	if !e.StopSync() {
		return errors.New("nothing is syncing right now")
	}
	return nil
}
