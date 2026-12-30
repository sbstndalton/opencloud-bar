//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

var errNoOSUnmount = errors.New("no OS unmount")

func mountCommand() string {
	if runtime.GOOS == "darwin" {
		return "nfsmount" // no FUSE needed on macOS
	}
	return "mount"
}

// mountProblem says why the drive can't start, or "" (Windows checks for WinFsp).
func mountProblem() string { return "" }

func hideWindow(*exec.Cmd) {}

func interrupt(c *exec.Cmd) {
	if c.Process != nil {
		_ = c.Process.Signal(os.Interrupt)
	}
}

// prepareMountPoint creates the folder FUSE mounts over.
func prepareMountPoint(target string) string {
	_ = os.MkdirAll(target, 0o700)
	return ""
}

// foreignMount: something that isn't rclone's (the user's own sshfs, a disk) is mounted at target.
func foreignMount(target string) bool {
	if runtime.GOOS != "linux" {
		return false // the Go app runs on macOS for development only
	}
	kind := linuxMountType(target)
	return kind != "" && kind != "fuse.rclone"
}

// linuxMountType is the kind of file system mounted at target, "" for none. It reads the
// kernel's list, so a dead mount can't block it.
func linuxMountType(target string) string {
	target = filepath.Clean(target)
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	kind := ""
	for _, line := range strings.Split(string(b), "\n") {
		// "36 35 98:0 /root /mount/point rw,noatime shared:1 - fuse.rclone source options"
		mount, fs, ok := strings.Cut(line, " - ")
		if f := strings.Fields(mount); ok && len(f) > 4 && unescapeMount(f[4]) == target {
			kind, _, _ = strings.Cut(fs, " ") // the last one is on top
		}
	}
	return kind
}

// isMounted reports whether target is a mount point, without touching the (possibly dead) mount.
func isMounted(target string) bool {
	target = filepath.Clean(target)
	if runtime.GOOS == "linux" {
		return linuxMountType(target) != ""
	}
	out, err := exec.Command("/sbin/mount").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), " on "+target+" (")
}

func unescapeMount(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func unmountOS(target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.CommandContext(ctx, "/usr/sbin/diskutil", "unmount", target)
	} else {
		cmd = exec.CommandContext(ctx, "fusermount3", "-u", target)
		if _, err := exec.LookPath("fusermount3"); err != nil {
			cmd = exec.CommandContext(ctx, "fusermount", "-u", target)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func forceUnmount(target string) {
	if runtime.GOOS == "darwin" {
		if exec.Command("/sbin/umount", target).Run() != nil {
			_ = exec.Command("/usr/sbin/diskutil", "unmount", "force", target).Run()
		}
		return
	}
	if exec.Command("fusermount3", "-uz", target).Run() != nil {
		_ = exec.Command("fusermount", "-uz", target).Run()
	}
}

// trashName says where moveToTrash puts things, for messages.
func trashName() string { return "the trash" }

func moveToTrash(path string) error {
	if runtime.GOOS == "darwin" {
		return os.Rename(path, uniquePath(filepath.Join(home(), ".Trash", filepath.Base(path))))
	}
	if _, err := exec.LookPath("gio"); err == nil {
		if exec.Command("gio", "trash", path).Run() == nil {
			return nil
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		dataHome = filepath.Join(home(), ".local", "share")
	}
	err = trashInto(filepath.Join(dataHome, "Trash"), abs, abs)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	// On another disk: the trash at the top of that disk, with the path from there (the spec).
	top := diskTop(abs)
	rel, rerr := filepath.Rel(top, abs)
	if rerr != nil {
		return err
	}
	return trashInto(filepath.Join(top, fmt.Sprintf(".Trash-%d", os.Getuid())), abs, rel)
}

// trashInto moves abs into a trash folder; from is the original path its record gives, which
// file managers use for Restore.
func trashInto(trash, abs, from string) error {
	files, info := filepath.Join(trash, "files"), filepath.Join(trash, "info")
	if err := os.MkdirAll(files, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	dest := uniquePath(filepath.Join(files, filepath.Base(abs)))
	record := filepath.Join(info, filepath.Base(dest)+".trashinfo")
	ti := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n", (&url.URL{Path: from}).EscapedPath(), time.Now().Format("2006-01-02T15:04:05"))
	if err := os.WriteFile(record, []byte(ti), 0o600); err != nil {
		return err
	}
	if err := os.Rename(abs, dest); err != nil {
		_ = os.Remove(record)
		return err
	}
	return nil
}

// diskTop is the topmost folder of the disk p is on.
func diskTop(p string) string {
	dev := func(p string) (uint64, bool) {
		var st syscall.Stat_t
		err := syscall.Stat(p, &st)
		return uint64(st.Dev), err == nil
	}
	want, ok := dev(filepath.Dir(p)) // not p: it can be a link
	for d := filepath.Dir(p); ok; d = filepath.Dir(d) {
		up := filepath.Dir(d)
		if got, _ := dev(up); up == d || got != want {
			return d
		}
	}
	return filepath.Dir(p)
}

func uniquePath(p string) string {
	if !exists(p) {
		return p
	}
	for i := 2; ; i++ {
		q := fmt.Sprintf("%s %d", p, i)
		if !exists(q) {
			return q
		}
	}
}

func openPath(p string) {
	if runtime.GOOS == "darwin" {
		_ = startReaped(exec.Command("open", p))
		return
	}
	_ = startReaped(exec.Command("xdg-open", p))
}

func hasDisplay() bool {
	return runtime.GOOS == "darwin" || os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

// Dialogs use zenity on Linux (if installed) and osascript on macOS.
func dialogConfirm(title, text, button string) bool {
	if runtime.GOOS == "darwin" {
		script := fmt.Sprintf(`display dialog %q with title %q buttons {"Cancel", %q} default button "Cancel"`, text, title, button)
		return exec.Command("osascript", "-e", script).Run() == nil
	}
	if _, err := exec.LookPath("zenity"); err != nil {
		return false
	}
	return exec.Command("zenity", "--question", "--no-markup", "--title", title, "--text", text, "--ok-label", button, "--cancel-label", "Cancel", "--width", "420").Run() == nil
}

func dialogAlert(title, text string) {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("osascript", "-e", fmt.Sprintf(`display alert %q message %q`, title, text)).Run()
		return
	}
	if _, err := exec.LookPath("zenity"); err == nil {
		_ = exec.Command("zenity", "--info", "--no-markup", "--title", title, "--text", text, "--width", "420").Run()
		return
	}
	// No zenity: a notification at least, and the log, so the message isn't lost.
	appLog("message: %s: %s", title, text)
	_ = desktopNotify(title, text)
}

func dialogPickFolder(start, prompt string) (string, bool) {
	var out []byte
	var err error
	if runtime.GOOS == "darwin" {
		out, err = exec.Command("osascript", "-e", fmt.Sprintf(`POSIX path of (choose folder with prompt %q default location POSIX file %q)`, prompt, start)).Output()
	} else {
		if _, lerr := exec.LookPath("zenity"); lerr != nil {
			return "", false
		}
		out, err = exec.Command("zenity", "--file-selection", "--directory", "--title", prompt, "--filename", start+"/").Output()
	}
	if err != nil {
		return "", false
	}
	return strings.TrimRight(strings.TrimSpace(string(out)), "/"), true
}

// openURL opens a web address in the default browser.
func openURL(u string) error {
	if runtime.GOOS == "darwin" {
		return startReaped(exec.Command("open", u))
	}
	return startReaped(exec.Command("xdg-open", u))
}

// dialogEntry asks for one line of text. ok is false if cancelled or if no dialog tool is available.
func dialogEntry(title, prompt, def string) (string, bool) {
	if runtime.GOOS == "darwin" {
		script := fmt.Sprintf(`text returned of (display dialog %q with title %q default answer %q buttons {"Cancel", "OK"} default button "OK")`, prompt, title, def)
		out, err := exec.Command("osascript", "-e", script).Output()
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(out)), true
	}
	if _, err := exec.LookPath("zenity"); err != nil {
		return "", false
	}
	out, err := exec.Command("zenity", "--entry", "--title", title, "--text", prompt, "--entry-text", def, "--width", "420").Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// hasDialogs reports whether dialogs can be shown (Linux needs zenity).
func hasDialogs() bool {
	if runtime.GOOS == "darwin" {
		return true
	}
	_, err := exec.LookPath("zenity")
	return err == nil
}

// desktopNotify shows a notification: notify-send on Linux (part of libnotify; skipped if it
// isn't installed), osascript on macOS (development runs only; the Mac app is the Swift one).
func desktopNotify(title, body string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("osascript", "-e", "on run argv", "-e", "display notification (item 2 of argv) with title (item 1 of argv)",
			"-e", "end run", title, body).Run()
	}
	p, err := exec.LookPath("notify-send")
	if err != nil {
		return fmt.Errorf("notify-send isn't installed")
	}
	return exec.Command(p, "--app-name=OpenCloud Bar", "--icon=opencloud-bar", "--", title, body).Run()
}
