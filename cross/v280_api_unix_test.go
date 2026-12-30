//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

func trashEnv(t *testing.T, data string) {
	t.Setenv("PATH", t.TempDir()) // no gio
	t.Setenv("XDG_DATA_HOME", data)
}

// Trash spec: Path= is percent-encoded.
func TestTrashInfoIsPercentEncoded(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "50%20off äé")
	_ = os.MkdirAll(src, 0o700)
	if err := trashInto(filepath.Join(d, "data/Trash"), src, src); err != nil { // moveToTrash uses it on Linux only
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(d, "data/Trash/info/50%20off äé.trashinfo"))
	var got string
	for _, l := range strings.Split(string(b), "\n") {
		if s, ok := strings.CutPrefix(l, "Path="); ok {
			got, _ = url.PathUnescape(s) // what every file manager does on Restore
		}
	}
	if got != src {
		t.Errorf("Restore would go to %q, want %q", got, src)
	}
}

// Another disk: its own trash (.Trash-<uid> at its top), as the trash spec says, and no
// left-over .trashinfo in the home trash.
func TestTrashOnAnotherDisk(t *testing.T) {
	d := t.TempDir()
	shm, err := os.MkdirTemp("/dev/shm", "ocb-test")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(shm)
	if diskTop(shm) == "" {
		t.Skip("/dev/shm isn't a disk of its own here")
	}
	trashEnv(t, filepath.Join(d, "data"))
	src := filepath.Join(shm, filepath.Base(shm)+"-Docs")
	writeFile(t, filepath.Join(src, "a.txt"), "x", time.Now())
	if err := moveToTrash(src); err != nil {
		t.Fatal(err)
	}
	top := filepath.Join("/dev/shm", fmt.Sprintf(".Trash-%d", os.Getuid()))
	moved, info := filepath.Join(top, "files", filepath.Base(src)), filepath.Join(top, "info", filepath.Base(src)+".trashinfo")
	defer func() { _ = os.RemoveAll(moved); _ = os.Remove(info) }()
	if exists(src) || !exists(filepath.Join(moved, "a.txt")) || !exists(info) {
		t.Errorf("not in that disk's trash: %v %v %v", exists(src), exists(moved), exists(info))
	}
	if ents, _ := os.ReadDir(filepath.Join(d, "data/Trash/info")); len(ents) != 0 {
		t.Errorf("orphan in the home trash: %v", ents[0].Name())
	}
}

// The credential store not answering isn't a sign-out.
func TestCredentialStoreHiccupIsNotASignOut(t *testing.T) {
	f := signedInFake(t)
	expireCachedToken(t, 10*time.Second)
	keyring.MockInitWithError(errors.New("org.freedesktop.DBus.Error.ServiceUnknown"))
	_, err := accessToken(f.srv.URL)
	if errors.Is(err, errSignedOut) {
		t.Errorf("a credential store that doesn't answer is reported as signed out: %v", err)
	}
	e := NewEngine()
	if e.signedOut {
		t.Error("app starts as signed out")
	}
	// the store answers again
	keyring.MockInit()
	_ = keyring.Set(keyringService, f.srv.URL+"|alice", "refresh-0")
	if _, err := accessToken(f.srv.URL); err != nil {
		t.Fatalf("the sign-in was good all along: %v", err)
	}
	if !e.authReady() {
		t.Error("the engine stays signed out although the sign-in works again")
	}
}

// The file fallback is newer than what the store still has.
func TestNewestRefreshTokenWins(t *testing.T) {
	f := signedInFake(t) // store has refresh-0 for the account
	acct := f.srv.URL + "|alice"
	keyring.MockInitWithError(errors.New("locked"))
	f.mu.Lock()
	f.refreshToken = "refresh-new"
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := signIn(ctx, f.srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	// store unlocked later, still holding the old token (Delete failed too)
	keyring.MockInit()
	_ = keyring.Set(keyringService, acct, "refresh-0")
	expireCachedToken(t, 10*time.Second)
	if _, err := accessToken(f.srv.URL); err != nil {
		_, ferr := os.Stat(refreshFallback())
		t.Errorf("signed out by a stale entry: %v (good token file deleted: %v)", err, os.IsNotExist(ferr))
	}
}

// A holder that takes minutes (the computer slept) keeps the lock; its end frees it.
func TestSlowLockHolderKeepsItsLock(t *testing.T) {
	testEnv(t)
	p := authLockFile()
	a, err := lockFile(p)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(p, old, old)
	got := make(chan func(), 1)
	go func() {
		if b, err := lockFile(p); err == nil {
			got <- b
		}
	}()
	select {
	case <-got:
		t.Fatal("a second holder took the lock while the first still had it")
	case <-time.After(300 * time.Millisecond):
	}
	a()
	select {
	case b := <-got:
		b()
	case <-time.After(5 * time.Second):
		t.Fatal("the lock wasn't free after its holder let go")
	}
}

// Sign In again while the first attempt still waits (the tab was closed).
func TestSecondSignInReplacesTheFirst(t *testing.T) {
	testEnv(t)
	t.Setenv("PATH", t.TempDir())
	f := newFakeOIDC(t)
	var opened atomic.Int32
	browse := openBrowser
	openBrowser = func(u string) error {
		if opened.Add(1) == 1 {
			return nil // the user closes this tab
		}
		return browse(u)
	}
	t.Cleanup(func() { openBrowser = browse })
	e := NewEngine()
	first := make(chan struct{})
	go func() { signInWith(e, f.srv.URL); close(first) }()
	waitFor(t, func() bool { return opened.Load() == 1 })
	signInWith(e, f.srv.URL)
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("the first attempt still waits")
	}
	if e.config().ServerURL == "" || e.signedOut {
		t.Errorf("the second Sign In did nothing (opened %d)", opened.Load())
	}
}

// Signing in again while a sync still runs.
func TestSignInDuringSyncAppliesAfterIt(t *testing.T) {
	testEnv(t)
	t.Setenv("PATH", t.TempDir())
	f := newFakeOIDC(t)
	e := NewEngine()
	e.mu.Lock()
	e.signedOut = true
	e.lanes = 1
	e.busyLocked()
	e.mu.Unlock()
	signInWith(e, f.srv.URL)
	e.mu.Lock()
	e.lanes = 0
	e.busyLocked()
	e.mu.Unlock()
	e.runsIdle()
	waitFor(t, func() bool { return e.config().ServerURL != "" })
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.signedOut {
		t.Error("still signed out")
	}
}

// An open settings window's session ends after 12 h although it asks every 3 s.
func TestSettingsSessionLastsWhileInUse(t *testing.T) {
	r := newUIRig(t)
	r.login()
	for i := 0; i < 25; i++ {
		r.clock = r.clock.Add(30 * time.Minute)
		if resp, _ := r.do("GET", "/ui/api/goto", "", "", nil); resp.StatusCode != 200 {
			t.Fatalf("after %v of use: %d", time.Duration(i+1)*30*time.Minute, resp.StatusCode)
		}
	}
}

// A restore waits as long as its context says, and a server that never answered may still finish.
func TestSlowRestoreIsNotAFailure(t *testing.T) {
	if davClient.Timeout != 0 || davClient.CheckRedirect == nil {
		t.Errorf("davClient: %v, follows redirects: %v", davClient.Timeout, davClient.CheckRedirect == nil)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := restoreVersion(ctx, srv.URL+"/meta/x/v", "k", srv.URL+"/f", "tok")
	if !errors.Is(err, errNoAnswer) || !strings.Contains(mayStillFinish(err).Error(), "may still finish") {
		t.Errorf("%v", err)
	}
}

// A redirect must not carry the refresh token to another address.
func TestTokenRequestFollowsNoRedirect(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Store(true) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if _, err := postToken(context.Background(), srv.URL, url.Values{"refresh_token": {"secret"}}); err == nil || leaked.Load() {
		t.Errorf("err %v, sent on: %v", err, leaked.Load())
	}
}

// Linux names with ":" or "\".
func TestNamesWithColonOrBackslash(t *testing.T) {
	e, _, f := syncRig(t, false)
	local := e.config().Local(f)
	writeFile(t, filepath.Join(local, "Notes: 2026", "a.txt"), "x", time.Now())
	if _, err := e.ListItems("Docs", "Notes: 2026"); err != nil {
		t.Errorf("share/history picker: %v", err)
	}
	if _, err := e.itemLocal("Docs", "Notes: 2026/a.txt"); err != nil {
		t.Errorf("Show in Folder: %v", err)
	}
	if rel, err := cleanItemRel(`a\b.txt`); err == nil && rel != `a\b.txt` {
		t.Errorf(`history of a\b.txt acts on %q`, rel)
	}
}

func TestUpdateCheckInProgressIsSaid(t *testing.T) {
	testEnv(t)
	u := newUpdater()
	u.state.Checking = true
	if !u.Check(context.Background()).Checking {
		t.Error("nothing says that a check is running")
	}
}
