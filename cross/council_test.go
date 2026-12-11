package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTimerCooldownStartsAfterCompletion(t *testing.T) {
	f := KeptFolder{Path: "Big"}
	start := time.Unix(1_000_000, 0)
	duration := 2 * time.Hour
	e := &Engine{cfg: Config{SyncIntervalSeconds: 300}, runTimes: map[string]runTimes{
		f.Key(): {start: start, dur: duration},
	}}
	completed := start.Add(duration)
	if !e.pacedOutLocked(f, completed.Add(time.Second)) || !e.pacedOutLocked(f, completed.Add(3*time.Hour)) {
		t.Fatal("a two-hour run should still be cooling down three hours after completion")
	}
	if e.pacedOutLocked(f, completed.Add(4*time.Hour)) {
		t.Fatal("run should be eligible again after its four-hour cooldown")
	}
}

func TestBisyncStatsReportProgressOnlyWhenCountersChange(t *testing.T) {
	progress := make(chan struct{}, 1)
	sf := &statsFilter{progress: progress}
	feed := func(iter, bytes, listed int, want bool) {
		t.Helper()
		fmt.Fprintf(sf, "2026/12/11 12:00:00 NOTICE:\nTransferred: %d B / 1 MiB, 0%%, %d B/s, ETA -\nChecks: 0 / 1, 0%%, Listed %d\nElapsed time: %ds\n\n",
			bytes, iter, listed, iter)
		select {
		case <-progress:
			if !want {
				t.Fatal("repeated counters should not refresh the inactivity deadline")
			}
		default:
			if want {
				t.Fatal("changed counters should refresh the inactivity deadline")
			}
		}
	}
	feed(1, 0, 0, true)
	feed(2, 0, 0, false)
	feed(3, 0, 1, true)
	feed(4, 12, 1, true)
	feed(5, 12, 1, false)
}

func TestAuthBackoffAndLogDeduplication(t *testing.T) {
	e := &Engine{}
	now := time.Unix(1_000_000, 0)
	for i, seconds := range []int{30, 60, 120, 240, 300, 300} {
		shouldLog := e.noteAuthResultLocked(errors.New("HTTP 502"), now)
		if shouldLog != (i == 0) || e.authRetryAt.Sub(now) != time.Duration(seconds)*time.Second {
			t.Fatalf("failure %d: log=%v, delay=%v", i+1, shouldLog, e.authRetryAt.Sub(now))
		}
	}
	if !e.noteAuthResultLocked(errors.New("HTTP 503"), now) {
		t.Error("a different error should be logged")
	}
	e.noteAuthResultLocked(nil, now)
	if !e.noteAuthResultLocked(errors.New("HTTP 503"), now) || e.authRetryAt.Sub(now) != 30*time.Second {
		t.Error("a successful refresh should reset the backoff and log deduplication")
	}
}

func TestUserInfoRedirectIsRejected(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("userinfo followed a redirect")
		fmt.Fprint(w, `{"preferred_username":"unexpected"}`)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()
	if _, err := fetchUsername(context.Background(), source.URL, "test-token"); err == nil {
		t.Fatal("userinfo accepted a redirect")
	}
}

func TestWindowsMountArgvUsesNetworkModeForDriveLettersOnly(t *testing.T) {
	for _, tc := range []struct {
		target  string
		os      string
		network bool
	}{
		{`X:`, "windows", true},
		{`C:\Users\Sam\OpenCloud`, "windows", false},
		{"/mnt/OpenCloud", "linux", false},
	} {
		args := mountArgs(Config{RcloneRemote: "test:", VolumeName: "OpenCloud"}, "mount", tc.target, "cache", tc.os)
		if args[0] != "mount" || args[2] != tc.target || slices.Contains(args, "--network-mode") != tc.network {
			t.Errorf("%s mount %q: %v", tc.os, tc.target, args)
		}
	}
}

func TestSettingsWindowAcceptsOnlyTheLoopbackLoginURL(t *testing.T) {
	for url, want := range map[string]bool{
		"http://127.0.0.1:9000/ui/login?code=x":          true,
		"http://127.0.0.1:@evil.com/ui/login?":           false,
		"http://sam@127.0.0.1:9000/ui/login?code=x":      false,
		"https://127.0.0.1:9000/ui/login?code=x":         false,
		"http://127.0.0.1.evil.com:9000/ui/login?code=x": false,
		"http://127.0.0.1:9000/?redirect=/ui/login?":     false,
		"http://127.0.0.1:9000/ui/login/extra?code=x":    false,
	} {
		if got := validSettingsWindowURL(url); got != want {
			t.Errorf("validSettingsWindowURL(%q) = %v, want %v", url, got, want)
		}
	}
	if !validSection("transfers") {
		t.Error("the Transfers section must be a valid navigation target")
	}
}

func TestConfigRejectsUnsafeSSHHostsAndFilterLines(t *testing.T) {
	cfg := defaultConfig()
	for _, host := range []string{"-option", " user@example.test", "example.test\t", "example.test\u00a0", "a\nb"} {
		bad := cfg
		bad.SSHHost = host
		if bad.Validate() == nil {
			t.Errorf("accepted unsafe host %q", host)
		}
	}
	for _, line := range []string{"- *.tmp\n+ **", "\r- *.tmp", "- *.tmp\x00", "- *.tmp\u2028+ **"} {
		bad := cfg
		bad.CommonFilters = []string{line}
		if bad.Validate() == nil {
			t.Errorf("accepted common filter %q", line)
		}
		bad.CommonFilters = nil
		bad.Kept = []KeptFolder{{Path: "Docs", StateName: "docs", ExtraFilters: []string{line}}}
		if bad.Validate() == nil {
			t.Errorf("accepted folder filter %q", line)
		}
		if _, err := checkFilters("test filters", []string{line}); err == nil {
			t.Errorf("settings API accepted filter %q", line)
		}
	}
	cfg.SSHHost = "sam@example.test"
	cfg.DavPath = "/remote.php/dav/files/SUPERUSER"
	if err := cfg.Validate(); err != nil || !cfg.Configured() {
		t.Fatalf("valid configured account: %v", err)
	}
	cfg.DavPath = "/remote.php/dav/files/USER"
	if cfg.Configured() {
		t.Error("accepted the setup placeholder as a real user")
	}
}

func TestBackupFilterPrecedesExplicitIncludes(t *testing.T) {
	cfg := Config{CommonFilters: []string{"+ **"}}
	f := KeptFolder{ExtraFilters: []string{"+ .opencloud-bar-backups/**"}}
	if got := filtersText(cfg, f); !strings.HasPrefix(got, backupFilter+"\n") {
		t.Fatalf("backup filter must match before user includes: %q", got)
	}
}

func TestDaemonKeepsControlAPIReachableUntilEngineShutdown(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	e := pausedRig(t, fmt.Sprintf(`,"localPort":%d,"notifications":false`, port-101))
	ctx, cancel := context.WithCancel(context.Background())
	e.workers.Add(1)
	releaseWorker := sync.OnceFunc(e.workers.Done)
	done := make(chan struct{})
	var daemonErr error
	go func() {
		defer close(done)
		daemonErr = runDaemonEngine(ctx, e, cancel, false)
	}()
	t.Cleanup(func() {
		releaseWorker()
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("the daemon failed to shut down")
		}
	})

	waitFor(t, func() bool { return portOpen(port) })
	token, err := apiToken(false)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	request := func(method, path string) {
		t.Helper()
		req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s returned HTTP %d", path, resp.StatusCode)
		}
	}
	request("POST", "/quit?force=1")
	waitFor(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.quitting
	})
	// Give the HTTP shutdown goroutine time to react to cancellation if it was
	// accidentally tied to the daemon context.
	for range 3 {
		time.Sleep(30 * time.Millisecond)
		request("GET", "/status")
	}

	releaseWorker()
	select {
	case <-done:
		if daemonErr != nil {
			t.Fatal(daemonErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the daemon did not finish shutting down")
	}
	if portOpen(port) {
		t.Fatal("the control listener survived shutdown")
	}
}

func TestFailedRunDoesNotExtendTimerCooldown(t *testing.T) {
	f := KeptFolder{Path: "Docs"}
	e := &Engine{cfg: Config{SyncIntervalSeconds: 300}, runTimes: map[string]runTimes{}}
	e.noteRunLocked(f, time.Now().Add(-time.Minute), true)
	for _, failedDuration := range []time.Duration{30 * time.Minute, 12 * time.Hour} {
		e.noteRunLocked(f, time.Now().Add(-failedDuration), false)
		if e.pacedOutLocked(f, time.Now().Add(e.cfg.interval())) {
			t.Errorf("a failed %s run delayed the next scheduled retry", failedDuration)
		}
	}
	if interval := 8 * time.Hour; pacedInterval(12*time.Hour, interval) != interval {
		t.Error("pacing shortened the configured eight-hour interval")
	}
}

func TestBisyncStatsTrackServerSideCopiesAndTransferPercentages(t *testing.T) {
	progress := make(chan struct{}, 1)
	sf := &statsFilter{progress: progress}
	block := func(copies, moves, percent, speed int, want bool) {
		t.Helper()
		fmt.Fprintf(sf, "2026/12/11 12:00:00 NOTICE:\nServer Side Copies: %d @ 5 MiB\nServer Side Moves: %d @ 1 MiB\nTransferring:\n * large file: %d%% / 10 MiB, %d MiB/s, %ds\n\n",
			copies, moves, percent, speed, speed)
		got := len(progress) != 0
		if got {
			<-progress
		}
		if got != want {
			t.Fatalf("copies=%d moves=%d percent=%d speed=%d: progress=%t, want %t", copies, moves, percent, speed, got, want)
		}
	}
	block(1, 1, 20, 1, true)
	block(1, 1, 20, 2, false)
	block(2, 1, 20, 2, true)
	block(2, 2, 20, 2, true)
	block(2, 2, 21, 2, true)
	block(2, 2, 21, 3, false)
}

func TestSyncConcurrencyDefaultsBoundsAndLegacySettings(t *testing.T) {
	testEnv(t)
	cfg := defaultConfig()
	if cfg.Transfers != 4 || cfg.Checkers != 12 || (Config{}).syncTransfers() != 4 || (Config{}).syncCheckers() != 12 {
		t.Fatalf("unexpected concurrency defaults: %d transfers, %d checkers", cfg.Transfers, cfg.Checkers)
	}
	for _, tc := range []struct {
		transfers, checkers int
		valid               bool
	}{
		{1, 1, true},
		{16, 32, true},
		{17, 32, false},
		{16, 33, false},
		{-1, 12, false},
		{4, -1, false},
	} {
		cfg.Transfers, cfg.Checkers = tc.transfers, tc.checkers
		if err := cfg.Validate(); (err == nil) != tc.valid {
			t.Errorf("cfg.Validate with %d transfers, %d checkers: %v", tc.transfers, tc.checkers, err)
		}
		p := configPatch{Transfers: &tc.transfers, Checkers: &tc.checkers}
		if err := p.validate(cfg, cfg); (err == nil) != tc.valid {
			t.Errorf("settings patch with %d transfers, %d checkers: %v", tc.transfers, tc.checkers, err)
		}
	}
	if err := os.MkdirAll(appDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFile(), []byte(`{"transfers":32,"checkers":64}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil || cfg.Transfers != 16 || cfg.Checkers != 32 {
		t.Fatalf("loading previous Go settings: %d transfers, %d checkers (%v)", cfg.Transfers, cfg.Checkers, err)
	}
	volumeName := "OpenCloud test"
	if _, err := applyConfigPatch(configPatch{VolumeName: &volumeName}); err != nil {
		t.Fatalf("saving unrelated settings alongside previous concurrency values: %v", err)
	}
}
