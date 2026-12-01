package main

import (
	"strings"
	"testing"
)

// 2.7.2: a saved config from before gets the new .git excludes once; a default the user
// removed stays removed; a config without commonFilters isn't touched.
func TestMigrateDefaultFiltersAddsGit(t *testing.T) {
	c := defaultConfig()
	c.CommonFilters = append([]string{"- *.bak"}, legacyDefaultFilters...)
	c.KnownDefaultFilters = nil
	if !migrateDefaultFilters(&c) {
		t.Fatal("no change")
	}
	for _, l := range []string{"- .git/**", "- **/.git/**", "- **/.git", "- *.bak"} {
		if !containsStr(c.CommonFilters, l) {
			t.Errorf("missing %q: %v", l, c.CommonFilters)
		}
	}
	if migrateDefaultFilters(&c) {
		t.Error("migrated twice")
	}
	// The user removes a .git line: it stays removed.
	var kept []string
	for _, l := range c.CommonFilters {
		if l != "- **/.git" {
			kept = append(kept, l)
		}
	}
	c.CommonFilters = kept
	if migrateDefaultFilters(&c) || containsStr(c.CommonFilters, "- **/.git") {
		t.Errorf("re-added a removed default: %v", c.CommonFilters)
	}
	// Already has the lines (a hand edit): no duplicates.
	d := defaultConfig()
	d.KnownDefaultFilters = nil
	migrateDefaultFilters(&d)
	if strings.Count(strings.Join(d.CommonFilters, "\n"), "- .git/**") != 1 {
		t.Errorf("duplicated: %v", d.CommonFilters)
	}
}
