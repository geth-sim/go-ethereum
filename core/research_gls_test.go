//go:build gls254 && cgo && amd64

package core

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/hashdb"
)

// Exercise native trie reads, before-images, updates, authentication, encoding
// and reloads. Memory-backed persistence isolates CPU cost from SSD variance;
// this is not an end-to-end block/LSM benchmark. Every case has a fresh database.
func BenchmarkResearchGLSOptions(b *testing.B) {
	for _, workers := range []int{1, 16} {
		for _, dirty := range []int{64, 512} {
			for _, mode := range []string{"baseline", "batch", "reuse", "both"} {
				b.Run(fmt.Sprintf("workers%d/dirty%d/%s", workers, dirty, mode), func(b *testing.B) {
					cfg := replayChainConfig("Outward").Replay
					cfg.Authentication, cfg.AuthMode, cfg.AuthCacheMode = "gls254", "incremental", "unified"
					cfg.AuthWorkers = workers
					cfg.GLSBatch = mode == "batch" || mode == "both"
					cfg.GLSNodeReuse = mode == "reuse" || mode == "both"
					disk := rawdb.NewMemoryDatabase()
					defer disk.Close()
					db := triedb.NewDatabase(disk, &triedb.Config{HashDB: hashdb.Defaults, Replay: cfg})
					defer db.Close()
					owner := crypto.Keccak256Hash([]byte("benchmark-contract"))
					native, err := trie.New(trie.StorageTrieID(types.EmptyRootHash, owner, types.EmptyRootHash), db)
					if err != nil {
						b.Fatal(err)
					}
					persist := func() {
						root, nodes := native.Commit(false)
						if nodes != nil {
							for _, n := range nodes.Nodes {
								if !n.IsDeleted() {
									if err := disk.Put(n.Hash.Bytes(), n.Blob); err != nil {
										b.Fatal(err)
									}
								}
							}
						}
						native, err = trie.New(trie.StorageTrieID(root, owner, root), db)
						if err != nil {
							b.Fatal(err)
						}
					}
					const population = 8192
					keys := make([][]byte, population)
					for i := range keys {
						var index [8]byte
						binary.BigEndian.PutUint64(index[:], uint64(i))
						keys[i] = crypto.Keccak256(index[:])
						if err := native.Update(keys[i], []byte{1}); err != nil {
							b.Fatal(err)
						}
					}
					cfg.SetVersion(1)
					native.AuthenticationRoot()
					persist()
					changed := make([][]byte, dirty)
					values := make([][]byte, dirty)
					b.ReportAllocs()
					b.ResetTimer()
					for round := 0; round < b.N; round++ {
						cfg.SetVersion(uint64(round + 2))
						for i := range changed {
							changed[i] = keys[((round*dirty+i)*7919)%population]
							values[i] = make([]byte, 32)
							binary.BigEndian.PutUint64(values[i][:8], uint64(round+2))
						}
						if err := native.UpdateBatch(changed, values); err != nil {
							b.Fatal(err)
						}
						native.AuthenticationRoot()
						persist()
					}
					b.StopTimer()
				})
			}
		}
	}
}
