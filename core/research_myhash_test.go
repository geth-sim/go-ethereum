//go:build linux

package core

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/hashdb"
)

// Includes native path prefetch, updates, authentication, persistence and reload.
// This synthetic workload is not block replay.
type myHashWorkload struct {
	path  string
	t     testing.TB
	cfg   *common.ReplayConfig
	disk  ethdb.Database
	db    *triedb.Database
	trie  *trie.Trie
	owner common.Hash
	keys  [][]byte
}

func newMyHashWorkload(t testing.TB, mode string, population int, onDisk bool) *myHashWorkload {
	cfg := replayChainConfig("PV").Replay
	cfg.Authentication, cfg.AuthMode, cfg.AuthCacheMode = "keccak", "full", "unified"
	cfg.AuthWorkers, cfg.AuthCacheMiB = 16, 32
	cfg.MyHashParallelReads = mode == "parallel" || mode == "optimized"
	cfg.MyHashCacheWrite = mode == "cache-write" || mode == "optimized"
	disk := rawdb.NewMemoryDatabase()
	path := t.TempDir()
	if onDisk {
		disk.Close()
		kv, err := pebble.New(path, 16, 128, "", false)
		if err != nil {
			t.Fatal(err)
		}
		disk = rawdb.NewDatabase(kv)
	}
	db := triedb.NewDatabase(disk, &triedb.Config{HashDB: hashdb.Defaults, Replay: cfg})

	w := &myHashWorkload{path: path, t: t, cfg: cfg, disk: disk, db: db, owner: crypto.Keccak256Hash([]byte("myhash-benchmark")), keys: make([][]byte, population)}
	t.Cleanup(func() { w.db.Close(); w.disk.Close() })
	var err error
	w.trie, err = trie.New(trie.StorageTrieID(types.EmptyRootHash, w.owner, types.EmptyRootHash), db)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetVersion(1)
	for i := range w.keys {
		var index [8]byte
		binary.BigEndian.PutUint64(index[:], uint64(i))
		w.keys[i] = crypto.Keccak256(index[:])
		if err := w.trie.Update(w.keys[i], common.LeftPadBytes([]byte{1}, 32)); err != nil {
			t.Fatal(err)
		}
	}
	w.trie.AuthenticationRoot()
	w.persist()
	cfg.TakeStats()
	return w
}

func (w *myHashWorkload) persist() {
	root, nodes := w.trie.Commit(false)
	batch := w.disk.NewBatch()
	if nodes != nil {
		paths := make([]string, 0, len(nodes.Nodes))
		for path := range nodes.Nodes {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			n := nodes.Nodes[path]
			if !n.IsDeleted() {
				if err := batch.Put(n.Hash.Bytes(), n.Blob); err != nil {
					w.t.Fatal(err)
				}
			}
		}
	}
	if err := batch.Write(); err != nil {
		w.t.Fatal(err)
	}
	var err error
	w.trie, err = trie.New(trie.StorageTrieID(root, w.owner, root), w.db)
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *myHashWorkload) round(round, dirty int) common.Hash {
	w.cfg.SetVersion(uint64(round + 2))
	keys, values := make([][]byte, dirty), make([][]byte, dirty)
	for i := range keys {
		keys[i] = w.keys[((round*dirty+i)*7919)%len(w.keys)]
		values[i] = make([]byte, 32)
		binary.BigEndian.PutUint64(values[i], uint64(round+2))
		if round%3 == 2 && i%7 == 0 {
			values[i] = nil
		}
	}
	if err := w.trie.Prefetch(keys); err != nil {
		w.t.Fatal(err)
	}
	if err := w.trie.UpdateBatch(keys, values); err != nil {
		w.t.Fatal(err)
	}
	root := w.trie.AuthenticationRoot()
	w.persist()
	return root
}

func TestResearchMyHashReadOptions(t *testing.T) {
	cfg := replayChainConfig("PV").Replay
	cfg.Authentication, cfg.AuthMode, cfg.AuthCacheMode = "keccak", "full", "unified"
	cfg.AuthWorkers, cfg.AuthCacheMiB = 16, 32
	id := cfg.PersistenceID()
	cfg.MyHashParallelReads, cfg.MyHashCacheWrite = true, true
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.PersistenceID() != id {
		t.Fatal("execution options changed database compatibility")
	}
	cfg.AuthCacheMiB = 0
	if cfg.Validate() == nil {
		t.Fatal("cache-write accepted without a cache")
	}
	cfg.MyHashCacheWrite = false
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Authentication, cfg.AuthMode = "ristretto255", "incremental"
	if cfg.Validate() == nil {
		t.Fatal("myHash options accepted for another authenticator")
	}
}

func TestResearchMyHashReads(t *testing.T) {
	var expected [8]common.Hash
	for _, mode := range []string{"baseline", "parallel", "cache-write", "optimized"} {
		t.Run(mode, func(t *testing.T) {
			w := newMyHashWorkload(t, mode, 4096, true)
			if w.cfg.MyHashCacheWrite {
				cache := trie.AuthenticationCacheStats(w.cfg).MyHash
				if cache.SetCalls <= cache.Misses {
					t.Fatal("computed commitments were not cached")
				}
			}
			for round := range expected {
				got := w.round(round, 64)
				if mode == "baseline" {
					expected[round] = got
				}
				if got != expected[round] {
					t.Fatal("optimization changed root")
				}
				if audited, err := w.trie.AuditAuthentication(); err != nil || audited != got {
					t.Fatalf("persisted audit: %v", err)
				}
			}
		})
	}
}

// Quiesce the freshly populated database equally in both cases. Eviction only
// targets this benchmark's synced SST files; it never drops global OS caches.
func (w *myHashWorkload) reopen(cold bool) {
	root := w.trie.Hash()
	if err := w.disk.Compact(nil, nil); err != nil {
		w.t.Fatal(err)
	}
	w.db.Close()
	if err := w.disk.Close(); err != nil {
		w.t.Fatal(err)
	}
	if cold {
		files, err := filepath.Glob(filepath.Join(w.path, "*.sst"))
		if err != nil || len(files) == 0 {
			w.t.Fatalf("missing benchmark SST files: %v", err)
		}
		for _, name := range files {
			f, err := os.Open(name)
			if err != nil {
				w.t.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				f.Close()
				w.t.Fatal(err)
			}
			err = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
			f.Close()
			if err != nil {
				w.t.Fatal(err)
			}
		}
	}
	saved, err := json.Marshal(w.cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	cfg := new(common.ReplayConfig)
	if err := json.Unmarshal(saved, cfg); err != nil {
		w.t.Fatal(err)
	}
	cfg.SetVersion(w.cfg.Version())
	w.cfg = cfg
	kv, err := pebble.New(w.path, 16, 128, "", false)
	if err != nil {
		w.t.Fatal(err)
	}
	w.disk = rawdb.NewDatabase(kv)
	w.db = triedb.NewDatabase(w.disk, &triedb.Config{HashDB: hashdb.Defaults, Replay: w.cfg})
	w.trie, err = trie.New(trie.StorageTrieID(root, w.owner, root), w.db)
	if err != nil {
		w.t.Fatal(err)
	}
}

func myHashReadBytes(b *testing.B) uint64 {
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		b.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "read_bytes: "); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			if err != nil {
				b.Fatal(err)
			}
			return n
		}
	}
	b.Fatal("missing process I/O counter")
	return 0
}

func BenchmarkResearchMyHashReads(b *testing.B) {
	for _, cold := range []bool{false, true} {
		for _, mode := range []string{"baseline", "parallel", "cache-write", "optimized"} {
			b.Run(fmt.Sprintf("cold%t/%s", cold, mode), func(b *testing.B) {
				w := newMyHashWorkload(b, mode, 1048576, true)
				w.reopen(cold)
				readBefore := myHashReadBytes(b)
				b.ReportAllocs()
				b.ResetTimer()
				for round := 0; round < b.N; round++ {
					w.round(round, 256)
				}
				b.StopTimer()
				b.Logf("auth-root=%s", w.trie.AuthenticationRoot().Hex())
				b.ReportMetric(float64(myHashReadBytes(b)-readBefore)/float64(b.N), "disk-read-B/op")
				stats := w.cfg.TakeStats()
				b.ReportMetric(float64(stats.AuthNodeReads)/float64(b.N), "auth-reads/op")
			})
		}
	}
}
