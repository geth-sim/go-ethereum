package core

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/leveldb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/trie"
)

func TestReplayPathSuffixCodec(t *testing.T) {
	cfg := replayChainConfig("Outward").Replay
	cfg.StateOnly = true
	s := &replayPathSuffixStore{config: cfg}
	for _, epoch := range []uint64{1, 2, 128, 256, 1 << 32} {
		cfg.EpochSize = epoch
		for _, storage := range []bool{false, true} {
			width, owner := 53, common.Hash{}
			if storage {
				width, owner = 29, common.Hash{0xab, 0xcd}
			}
			for limit := 1; limit <= width; limit++ {
				cfg.PathOverflowSimState, cfg.PathOverflowSimStorage = limit, min(limit, 29)
				for _, length := range []int{0, limit - 1, limit, min(limit+1, width), width} {
					for _, version := range []uint64{0, 127, 128, 0xffffffff} {
						for _, branch := range []bool{false, true} {
							path := make([]byte, length)
							for i := range path {
								path[i] = byte(i*7+3) & 15
							}
							context := common.TrieNodeContext{Version: version, Owner: owner, Path: path, Branch: branch}
							key, err := cfg.NodeKey(context)
							if err != nil {
								t.Fatal(err)
							}
							got := s.physicalKey(key[:])
							// Independent oracle: encode a full-length path with its tail
							// zeroed; append a separately packed copy of the original tail.
							context.Path = bytes.Clone(path)
							if length > limit {
								clear(context.Path[limit:])
							}
							base, err := cfg.NodeKey(context)
							if err != nil {
								t.Fatal(err)
							}
							want := base.Bytes()
							for i := limit; i < length; i += 2 {
								v := path[i] << 4
								if i+1 < length {
									v |= path[i+1]
								}
								want = append(want, v)
							}
							if !bytes.Equal(got, want) {
								t.Fatalf("layout epoch=%d storage=%v limit=%d path=%x: %x != %x", epoch, storage, limit, path, got, want)
							}
							logical, err := s.logicalKey(got)
							if err != nil || !bytes.Equal(logical, key[:]) {
								t.Fatalf("round trip: %x %v", logical, err)
							}
							if length <= limit && &got[0] != &key[0] {
								t.Fatal("non-overflow key was copied")
							}
						}
					}
				}
			}
		}
	}
	// Identical inline prefixes and full lengths must still distinguish tails,
	// including a zero tail and an odd number of nibbles.
	cfg.PathOverflowSimState = 1
	var previous []byte
	for _, tail := range []byte{0, 1, 15} {
		key, err := cfg.NodeKey(common.TrieNodeContext{Path: []byte{2, tail}})
		if err != nil {
			t.Fatal(err)
		}
		disk := s.physicalKey(key[:])
		if len(disk) != 33 || disk[32] != tail<<4 {
			t.Fatal("lost zero/odd suffix")
		}
		if previous != nil && (!bytes.Equal(previous[:32], disk[:32]) || bytes.Equal(previous, disk)) {
			t.Fatal("suffix identity")
		}
		previous = disk
	}
	bad := bytes.Clone(previous)
	bad[32] |= 1
	if _, err := s.logicalKey(bad); err == nil {
		t.Fatal("accepted nonzero unused tail nibble")
	}
	for _, k := range [][]byte{append([]byte{'c'}, make([]byte, 32)...), append([]byte{'a'}, make([]byte, 32)...), append([]byte{'o'}, make([]byte, 64)...), []byte("SnapshotJournal")} {
		if !bytes.Equal(s.physicalKey(k), k) {
			t.Fatal("changed non-trie key")
		}
		if got, err := s.logicalKey(k); err != nil || !bytes.Equal(got, k) {
			t.Fatal("decoded non-trie key")
		}
	}
}

func TestReplayPathSuffixBatch(t *testing.T) {
	cfg := replayChainConfig("Outward").Replay
	cfg.PathOverflowSimState = 1
	raw := memorydb.New()
	defer raw.Close()
	s := &replayPathSuffixStore{raw, cfg}
	k, err := cfg.NodeKey(common.TrieNodeContext{Version: 9, Path: []byte{1, 2, 3}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(k[:], []byte("first")); err != nil {
		t.Fatal(err)
	}
	if found, _ := raw.Has(k[:]); found {
		t.Fatal("untransformed key reached DB")
	}
	if found, err := s.Has(k[:]); err != nil || !found {
		t.Fatal("logical Has failed", err)
	}
	if got, err := s.Get(k[:]); err != nil || string(got) != "first" {
		t.Fatal("logical Get failed", err)
	}
	b := s.NewBatch()
	defer b.Close()
	if err := b.Delete(k[:]); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(k[:], []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(); err != nil {
		t.Fatal(err)
	}
	replayed := memorydb.New()
	defer replayed.Close()
	if err := b.Replay(replayed); err != nil {
		t.Fatal(err)
	}
	if got, err := replayed.Get(k[:]); err != nil || string(got) != "second" {
		t.Fatal("batch replay lost logical key", err)
	}
	if replayed.Len() != 1 {
		t.Fatal("batch replay used disk keys")
	}
	b.Reset()
	if err := b.Delete(k[:]); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(); err != nil {
		t.Fatal(err)
	}
	if found, _ := s.Has(k[:]); found {
		t.Fatal("batch deletion failed")
	}
	if err := s.Put(k[:], []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(k[:]); err != nil {
		t.Fatal(err)
	}
	if raw.Len() != 0 {
		t.Fatal("direct deletion failed")
	}
}

func TestReplayPathSuffixConfig(t *testing.T) {
	cfg := replayChainConfig("Outward").Replay
	cfg.StateOnly = true
	base := cfg.PersistenceID()
	for _, limits := range [][2]int{{-1, 0}, {54, 0}, {0, -1}, {0, 30}} {
		cfg.PathOverflowSimState, cfg.PathOverflowSimStorage = limits[0], limits[1]
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted invalid limits", limits)
		}
	}
	cfg.PathOverflowSimState, cfg.PathOverflowSimStorage = 8, 6
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if base == cfg.PersistenceID() {
		t.Fatal("physical format absent from persistence ID")
	}
	cfg.StateOnly = false
	if err := cfg.Validate(); err == nil {
		t.Fatal("accepted chain data")
	}
	cfg.StateOnly = true
	cfg.KeyScheme = "H"
	if err := cfg.Validate(); err == nil {
		t.Fatal("accepted canonical hash keys")
	}
	cfg.KeyScheme = "Outward"
	cfg.PathOverflowSimState, cfg.PathOverflowSimStorage = 0, 0
	if cfg.PersistenceID() != base {
		t.Fatal("disabled mode changes format ID")
	}
	if _, err := cfg.NodeKey(common.TrieNodeContext{Owner: common.Hash{1}, Path: make([]byte, 30)}); err == nil {
		t.Fatal("simulation bypassed real path limit")
	}
}

func TestReplayPathSuffixRestart(t *testing.T) {
	genesis, blocks, _ := replayFixture(t)
	for _, engine := range []string{"pebble", "leveldb"} {
		for _, auth := range []string{"none", "keccak", "gls254"} {
			for _, snapshot := range []int{0, 4} {
				t.Run(fmt.Sprintf("%s/%s/snapshot%d", engine, auth, snapshot), func(t *testing.T) {
					config := func(spill bool) *BlockChainConfig {
						cfg := replayChainConfig("Outward")
						cfg.Replay.StateOnly, cfg.SnapshotLimit = true, snapshot
						cfg.Replay.Authentication, cfg.Replay.AuthMode = auth, "incremental"
						cfg.Replay.AuthWorkers, cfg.Replay.AuthCacheMode = 2, "unified"
						if auth == "keccak" {
							cfg.Replay.AuthMode = "full"
						}
						if auth == "gls254" {
							cfg.Replay.GLSBatch, cfg.Replay.GLSNodeReuse = true, true
						}
						if spill {
							cfg.Replay.PathOverflowSimState, cfg.Replay.PathOverflowSimStorage = 1, 1
						}
						return cfg
					}
					if _, err := trie.AuthenticationConfig(config(true).Replay); err != nil {
						if auth == "gls254" && strings.Contains(err.Error(), "build") {
							t.Skip(err)
						}
						t.Fatal(err)
					}
					path := filepath.Join(t.TempDir(), "db")
					var initial, resumed ReplayRoot
					var checkpoint ReplayResult
					for pass := 0; pass < 3; pass++ {
						first, last := pass*3, pass*3+3
						if pass == 2 {
							path, first, last = filepath.Join(t.TempDir(), "baseline"), 0, 6
						}
						var kv ethdb.KeyValueStore
						var err error
						if engine == "pebble" {
							kv, err = pebble.New(path, 16, 32, "test", false)
						} else {
							kv, err = leveldb.New(path, 16, 32, "test", false)
						}
						if err != nil {
							t.Fatal(err)
						}
						db, cfg := NewReplayDatabase(kv), config(pass < 2)
						defer db.Close()
						if pass == 1 {
							if err := RestoreReplay(db, genesis, cfg, initial, checkpoint, blocks[:3], nil); err != nil {
								t.Fatal(err)
							}
						}
						chain, err := NewBlockChain(db, genesis, ethash.NewFaker(), cfg)
						if err != nil {
							t.Fatal(err)
						}
						defer chain.Stop()
						if _, err := chain.InsertChain(blocks[first:last]); err != nil {
							t.Fatal(err)
						}
						block := blocks[last-1]
						if err := chain.VerifyReplayState(block); err != nil {
							t.Fatal(err)
						}
						if err := chain.VerifyReplayAuthentication(block); err != nil {
							t.Fatal(err)
						}
						initial, err = chain.ReplayRoot(genesis.ToBlock().Hash())
						if err != nil {
							t.Fatal(err)
						}
						head, err := chain.ReplayRoot(block.Hash())
						if err != nil {
							t.Fatal(err)
						}
						checkpoint = ReplayResult{Number: block.NumberU64(), BlockHash: block.Hash(), CanonicalRoot: block.Root(), ReplayRoot: head}
						if snapshot > 0 {
							if err := chain.snaps.Cap(head.PhysicalRoot, 0); err != nil {
								t.Fatal(err)
							}
						}
						if pass == 1 {
							resumed = head
						}
						if pass == 2 && (head.PhysicalRoot != resumed.PhysicalRoot || (head.AuthenticationRoot != nil && *head.AuthenticationRoot != *resumed.AuthenticationRoot)) {
							t.Fatal("spill/restart changed state or authentication")
						}
						// Root paths are empty: checkpoint sync can still use the raw
						// 32-byte root key, including the LevelDB synchronous rewrite.
						if found, err := kv.Has(head.PhysicalRoot[:]); err != nil || !found {
							t.Fatal("root key changed", err)
						}
						if level, ok := kv.(*leveldb.Database); ok {
							if err := level.SyncImmutableKey(head.PhysicalRoot[:]); err != nil {
								t.Fatal(err)
							}
						}
						it := kv.NewIterator(nil, nil)
						spilled := 0
						for it.Next() {
							k := it.Key()
							if len(k) > 32 && (k[0]>>6 == 0 || k[0]>>6 == 2) {
								spilled++
							}
						}
						if err := it.Error(); err != nil {
							t.Fatal(err)
						}
						it.Release()
						if (spilled > 0) != (pass < 2) {
							t.Fatal("overflow path was not exercised")
						}
						if err := initReplay(db, config(pass == 2)); err == nil {
							t.Fatal("accepted different path suffix format")
						}
						chain.Stop()
						if err := db.Close(); err != nil {
							t.Fatal(err)
						}
					}
				})
			}
		}
	}
}
