package main

import (
	"bytes"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

func TestOwnerIDsRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), ownerIDFilename)
	r, err := openOwnerIDs(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := common.Hash{1}, common.Hash{2}, common.Hash{3}
	if err := r.Register([]common.Hash{b, a, b}); err != nil {
		t.Fatal(err)
	}
	for i, owner := range []common.Hash{a, b} {
		if id, ok := r.Lookup(owner); !ok || id != uint64(i+1) {
			t.Fatalf("non-deterministic ID: %d", id)
		}
	}
	cp, err := r.Sync()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Register([]common.Hash{c}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Sync(); err != nil {
		t.Fatal(err)
	} // DB/checkpoint publication did not follow this sync.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte{1, 2, 3}) // plus a torn tail record
	f.Close()
	r, err = openOwnerIDs(path, cp)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Lookup(c); ok {
		t.Fatal("uncheckpointed ID survived recovery")
	}
	if err := r.Register([]common.Hash{c}); err != nil {
		t.Fatal(err)
	}
	if id, _ := r.Lookup(c); id != 3 {
		t.Fatal("replay changed allocation order")
	}
	count, size, err := r.Stats()
	if err != nil || count != 3 || size != int64(len(ownerIDHeader)+3*ownerIDRecordSize) {
		t.Fatalf("bad size: %d %d %v", count, size, err)
	}
	r.Close()
	if other, err := openOwnerIDs(path, nil); err == nil {
		other.Close()
		t.Fatal("overwrote an existing registry")
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"short", "corrupt", "wrong-checkpoint"} {
		t.Run(kind, func(t *testing.T) {
			data := append([]byte(nil), original...)
			checkpoint := *cp
			switch kind {
			case "short":
				data = data[:len(ownerIDHeader)+ownerIDRecordSize]
			case "corrupt":
				data[len(ownerIDHeader)+9] ^= 1
			case "wrong-checkpoint":
				checkpoint.Digest[0] ^= 1
			}
			p := filepath.Join(t.TempDir(), ownerIDFilename)
			if err := os.WriteFile(p, data, 0644); err != nil {
				t.Fatal(err)
			}
			if broken, err := openOwnerIDs(p, &checkpoint); err == nil {
				broken.Close()
				t.Fatal("accepted inconsistent registry")
			}
		})
	}
}

func TestOwnerIDsSeparateCollidingPrefixes(t *testing.T) {
	r, err := openOwnerIDs(filepath.Join(t.TempDir(), ownerIDFilename), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a := common.Hash{1}
	b := a
	b[31] = 2 // Same first 96 bits, distinct full owners.
	if err := r.Register([]common.Hash{b, a}); err != nil {
		t.Fatal(err)
	}
	for _, scheme := range []string{"VP", "PV", "Outward"} {
		cfg := &common.ReplayConfig{KeyScheme: scheme, Codec: "fixed32-v1", EpochSize: 128, OwnerIDMode: "sequential", OwnerIDs: r, StateOnly: true, SkipIntermediateRoot: true}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		x, err := cfg.NodeKey(common.TrieNodeContext{Owner: a, Version: 1})
		if err != nil {
			t.Fatal(err)
		}
		y, err := cfg.NodeKey(common.TrieNodeContext{Owner: b, Version: 1})
		if err != nil || x == y {
			t.Fatalf("owner collision survived: %s %v", scheme, err)
		}
		if _, err := cfg.NodeKey(common.TrieNodeContext{Owner: common.Hash{3}, Version: 1}); err == nil {
			t.Fatal("implicitly allocated unknown owner while hashing")
		}
		sequential := cfg.PersistenceID()
		cfg.OwnerIDMode = "prefix"
		prefix := cfg.PersistenceID()
		cfg.OwnerIDMode = ""
		if prefix != cfg.PersistenceID() || prefix == sequential {
			t.Fatal("persistent mode compatibility is incorrect")
		}
	}
}

// Signed blocks exercise allocation before parallel hashing, persisted state,
// authentication and restart with an independently rebuilt owner index.
func TestSequentialOwnerReplay(t *testing.T) {
	key, err := crypto.HexToECDSA("9c647b8b7c4e7c3490668fb6c11473619db80c93704c70893d3813af4090c39c")
	if err != nil {
		t.Fatal(err)
	}
	contracts := []common.Address{{1}, {2}, {3}}
	genesis := &core.Genesis{Config: params.AllEthashProtocolChanges, GasLimit: 8_000_000, Alloc: types.GenesisAlloc{
		crypto.PubkeyToAddress(key.PublicKey): {Balance: new(big.Int).Mul(big.NewInt(100), big.NewInt(params.Ether))},
	}}
	for i, addr := range contracts {
		account := types.Account{Balance: new(big.Int), Code: common.Hex2Bytes("60003560005500")}
		if i < 2 {
			account.Storage = map[common.Hash]common.Hash{{}: {1}}
		}
		genesis.Alloc[addr] = account
	}
	source, blocks, _ := core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), 4, func(i int, block *core.BlockGen) {
		addr := contracts[i%2]
		if i >= 2 {
			addr = contracts[2]
		} // new owner allocated only after restart
		tx, err := types.SignTx(types.NewTransaction(uint64(i), addr, new(big.Int), 100_000, big.NewInt(2_000_000_000), common.LeftPadBytes([]byte{byte(i + 5)}, 32)), types.LatestSigner(genesis.Config), key)
		if err != nil {
			t.Fatal(err)
		}
		block.AddTx(tx)
	})
	source.Close()
	for _, engine := range []string{"pebble", "leveldb"} {
		for _, variant := range []string{"VP", "PV", "Outward", "Outward-full", "Outward-full-spill"} {
			scheme, full := strings.Split(variant, "-")[0], strings.Contains(variant, "-full")
			for _, auth := range []string{"none", "keccak", "gls254"} {
				t.Run(engine+"/"+variant+"/"+auth, func(t *testing.T) {
					dir := t.TempDir()
					makeConfig := func(r *ownerIDLog) *core.BlockChainConfig {
						cfg := core.DefaultConfig()
						cfg.StateScheme, cfg.ArchiveMode, cfg.SnapshotLimit, cfg.TrieCleanLimit = rawdb.HashScheme, true, 0, 4
						cfg.Replay = &common.ReplayConfig{KeyScheme: scheme, Codec: "fixed32-v1", StateOnly: true, SkipIntermediateRoot: true, EpochSize: 128, StateDepth: 3, StorageDepth: 2, OwnerIDMode: "sequential", OwnerIDs: r, Authentication: auth, AuthMode: "incremental", AuthWorkers: 16, AuthCacheMode: "unified"}
						if full {
							cfg.Replay.OwnerIDMode, cfg.Replay.OwnerKeyBytes = "prefix", 32
							cfg.Replay.OwnerIDs, cfg.Replay.OwnerKeys = nil, r
						}
						if strings.HasSuffix(variant, "-spill") {
							cfg.Replay.PathOverflowSimState, cfg.Replay.PathOverflowSimStorage = 1, 1
						}
						if auth == "keccak" {
							cfg.Replay.AuthMode = "full"
						}
						if auth == "gls254" {
							cfg.Replay.GLSBatch, cfg.Replay.GLSNodeReuse = true, true
						}
						return cfg
					}
					if _, err := trie.AuthenticationConfig(makeConfig(nil).Replay); err != nil {
						if auth == "gls254" && strings.Contains(err.Error(), "build") {
							t.Skip(err)
						}
						t.Fatal(err)
					}
					var checkpoint, resumed replayCheckpoint
					for pass := 0; pass < 3; pass++ {
						first, last := pass*2, pass*2+2
						if pass == 2 {
							dir, first, last = t.TempDir(), 0, 4 // independent uninterrupted control
						}
						var saved *ownerIDCheckpoint
						if pass == 1 {
							saved = checkpoint.OwnerIDs
						}
						r, err := openOwnerLog(filepath.Join(dir, ownerIDFilename), saved, full)
						if err != nil {
							t.Fatal(err)
						}
						defer r.Close()
						kv, _, err := openReplayDatabase(filepath.Join(dir, "state"), engine, "snappy", 16, 32)
						if err != nil {
							t.Fatal(err)
						}
						db := core.NewReplayDatabase(kv)
						defer db.Close()
						cfg := makeConfig(r)
						if pass == 1 {
							if err := core.RestoreReplay(db, genesis, cfg, checkpoint.Genesis, checkpoint.Head, blocks[:2], nil); err != nil {
								t.Fatal(err)
							}
						}
						chain, err := core.NewBlockChain(db, genesis, ethash.NewFaker(), cfg)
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
						g, err := chain.ReplayRoot(genesis.ToBlock().Hash())
						if err != nil {
							t.Fatal(err)
						}
						head, err := chain.ReplayRoot(block.Hash())
						if err != nil {
							t.Fatal(err)
						}
						checkpoint = replayCheckpoint{Schema: 1, StateScheme: rawdb.HashScheme, Genesis: g, Head: core.ReplayResult{Number: block.NumberU64(), BlockHash: block.Hash(), CanonicalRoot: block.Root(), ReplayRoot: head}}
						if err := saveReplayCheckpoint(dir, kv, checkpoint, r); err != nil {
							t.Fatal(err)
						}
						data, err := os.ReadFile(filepath.Join(dir, "checkpoint.json"))
						if err != nil {
							t.Fatal(err)
						}
						if err := json.Unmarshal(data, &checkpoint); err != nil {
							t.Fatal(err)
						}
						if checkpoint.OwnerIDs.Count != uint64(min(pass+2, 3)) {
							t.Fatalf("incorrect owner count: %d", checkpoint.OwnerIDs.Count)
						}
						if pass == 1 {
							resumed = checkpoint
						} else if pass == 2 && (checkpoint.Head.PhysicalRoot != resumed.Head.PhysicalRoot || *checkpoint.OwnerIDs != *resumed.OwnerIDs) {
							t.Fatal("restart changed physical root or owner assignments")
						}
						it := kv.NewIterator(nil, nil)
						expanded := 0
						for it.Next() {
							if full && (it.Key()[0]>>6 == 0 || it.Key()[0]>>6 == 2) {
								if len(it.Key()) >= 52 {
									expanded++
								}
								continue
							}
							if len(it.Key()) != 32 && !(len(it.Key()) == 33 && bytes.HasPrefix(it.Key(), []byte("c"))) {
								t.Fatalf("non-state metadata leaked into DB: %x", it.Key())
							}
						}
						if err := it.Error(); err != nil {
							t.Fatal(err)
						}
						it.Release()
						if full && expanded == 0 {
							t.Fatal("full owner keys were not persisted")
						}
						chain.Stop()
						db.Close()
						r.Close()
					}
				})
			}
		}
	}
}
