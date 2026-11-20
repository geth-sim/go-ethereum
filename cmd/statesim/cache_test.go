package main

import (
	"strings"
	"testing"
)

func TestReplaySnapshotCachePolicy(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		enabled, explicit, nonArchive bool
		size                          int
		want                          [4]int // DB, clean trie, dirty trie, snapshot
	}{
		{"archive-off", false, false, false, -1, [4]int{2048, 2048, 0, 0}},
		{"archive-on", true, true, false, -1, [4]int{2048, 1229, 0, 819}},
		{"full-off", false, false, true, -1, [4]int{2048, 1024, 1024, 0}},
		{"full-on", true, true, true, -1, [4]int{2048, 615, 1024, 409}},
		{"legacy-off", false, false, false, 0, [4]int{2048, 2048, 0, 0}},
		{"legacy-on", false, false, false, 819, [4]int{2048, 1229, 0, 819}},
		{"custom-snapshot", true, true, true, 512, [4]int{2048, 512, 1024, 512}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enabled, snapshot, err := replaySnapshotCache(4096, tc.enabled, tc.explicit, tc.size, tc.nonArchive)
			if err != nil {
				t.Fatal(err)
			}
			db, trie, dirty, err := replayCacheSizes(4096, -1, -1, snapshot, tc.nonArchive)
			if err != nil || [4]int{db, trie, dirty, snapshot} != tc.want || enabled != (snapshot > 0) {
				t.Fatalf("got %d/%d/%d/%d, enabled=%t: %v", db, trie, dirty, snapshot, enabled, err)
			}
			if db+trie+dirty+snapshot != 4096 {
				t.Fatal("automatic cache allocation changed the total budget")
			}
		})
	}
	for _, tc := range []struct {
		enabled bool
		size    int
	}{{true, 0}, {false, 819}, {false, -2}} {
		if _, _, err := replaySnapshotCache(4096, tc.enabled, true, tc.size, false); err == nil {
			t.Fatalf("accepted invalid snapshot settings %+v", tc)
		}
	}
}

func TestReplayCacheBudgetEnforced(t *testing.T) {
	for _, tc := range []struct {
		name               string
		db, trie, snapshot int
		nonArchive         bool
	}{
		{"archive-explicit-over", 2048, 2049, 0, false},
		{"archive-snapshot-over", 2048, 2048, 819, false},
		{"full-from-archive-off", 2048, 2048, 0, true},
		{"full-from-archive-on", 2048, 1229, 819, true},
		{"auto-db-explicit-trie", -1, 2048, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := replayCacheSizes(4096, tc.db, tc.trie, tc.snapshot, tc.nonArchive); err == nil || !strings.Contains(err.Error(), "exceed -cache") {
				t.Fatalf("expected actionable budget error, got %v", err)
			}
		})
	}
	if _, _, _, err := replayCacheSizes(4096, 2048, 1024, 0, true); err != nil {
		t.Fatal("rejected explicit full-mode budget", err)
	}
}
