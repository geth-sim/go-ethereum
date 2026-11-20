package main

import (
	"errors"
	"fmt"
)

// Positive legacy -snapshot-cache values enable snapshots without -snapshot.
// Explicit contradictory flags fail instead of silently ignoring a setting.
func replaySnapshotCache(total int, enabled, explicit bool, size int, nonArchive bool) (bool, int, error) {
	if total < 32 || total > 1<<20 || size < -1 || size > 1<<20 {
		return false, 0, errors.New("invalid cache budget: require -cache 32..1048576 and -snapshot-cache >=0 or -1 for auto")
	}
	if !explicit && size >= 0 {
		enabled = size > 0
	}
	if (enabled && size == 0) || (!enabled && size > 0) {
		return false, 0, errors.New("conflicting -snapshot and -snapshot-cache; use -snapshot=true with -snapshot-cache=-1 for auto, or -snapshot=false with -snapshot-cache=0")
	}
	if !enabled {
		return false, 0, nil
	}
	if size == -1 {
		percent := 20
		if nonArchive {
			percent = 10
		}
		size = total * percent / 100
	}
	return true, size, nil
}

// Match Geth's hashdb allocation: DB 50%, dirty trie 0% archive/25% full,
// and the remaining memory for clean trie and snapshots. Integer rounding
// remainders go to clean trie. Native pathdb may cap its write buffer further.
func replayCacheSizes(total, db, trie, snapshot int, nonArchive bool) (int, int, int, error) {
	if total < 32 || total > 1<<20 || db < -1 || trie < -1 || snapshot < 0 || snapshot > 1<<20 {
		return 0, 0, 0, errors.New("invalid cache budget; require -cache 32..1048576, DB/trie sizes >=0 or -1 for auto, and nonnegative snapshot size")
	}
	dirty := 0
	if nonArchive {
		dirty = total * 25 / 100
	}
	if db == -1 {
		db = total * 50 / 100
	}
	if trie == -1 {
		trie = total - db - dirty - snapshot
	}
	if db < 16 || db > 1<<20 || trie < 0 || trie > 1<<20 {
		return 0, 0, 0, errors.New("cache budget exhausted or invalid: require DB >=16 MiB and nonnegative remaining trie cache")
	}
	if sum := db + trie + dirty + snapshot; sum > total {
		return 0, 0, 0, fmt.Errorf("cache allocations exceed -cache: DB %d + clean trie %d + dirty trie %d + snapshot %d = %d MiB > %d MiB; use -db-cache=-1 -trie-cache=-1 for automatic allocation", db, trie, dirty, snapshot, sum, total)
	}
	return db, trie, dirty, nil
}
