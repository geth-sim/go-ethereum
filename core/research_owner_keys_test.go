package core

import (
	"bytes"
	"fmt"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
)

type testOwnerKeys map[[12]byte]common.Hash

func (r testOwnerKeys) Register(owners []common.Hash) error {
	for _, owner := range owners {
		r[[12]byte(owner[:12])] = owner
	}
	return nil
}
func (r testOwnerKeys) ResolvePrefix(p [12]byte) (common.Hash, bool) { h, ok := r[p]; return h, ok }

func TestReplayFullOwnerCodec(t *testing.T) {
	cfg := replayChainConfig("Outward").Replay
	cfg.StateOnly, cfg.OwnerKeyBytes = true, 32
	owner := common.HexToHash("0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef01")
	registry := testOwnerKeys{}
	registry.Register([]common.Hash{owner})
	cfg.OwnerKeys = registry
	s := &replayPathSuffixStore{config: cfg}
	// Independent bit-string oracle includes every possible cold-key alignment.
	for exponent := 0; exponent <= 32; exponent++ {
		cfg.EpochSize = uint64(1) << exponent
		for _, spill := range []int{0, 2, 29} {
			cfg.PathOverflowSimStorage = spill
			for _, length := range []int{0, 2, 3, 29} {
				for _, branch := range []bool{false, true} {
					path := make([]byte, length)
					for i := range path {
						path[i] = byte(i % 16)
					}
					key, err := cfg.NodeKey(common.TrieNodeContext{Version: 129, Owner: owner, Path: path, Branch: branch})
					if err != nil {
						t.Fatal(err)
					}
					got, err := s.encodeKey(key[:])
					if err != nil {
						t.Fatal(err)
					}
					base := s.physicalKey(key[:])
					var baseBits, tailBits string
					for _, b := range base {
						baseBits += fmt.Sprintf("%08b", b)
					}
					for _, b := range owner[12:] {
						tailBits += fmt.Sprintf("%08b", b)
					}
					end := 2 + 32 + 4 + 96
					if branch && length <= cfg.StorageDepth {
						end -= exponent
					}
					encoded := baseBits[:end] + tailBits + baseBits[end:]
					want := make([]byte, len(encoded)/8)
					for i := range want {
						v, _ := strconv.ParseUint(encoded[i*8:i*8+8], 2, 8)
						want[i] = byte(v)
					}
					if !bytes.Equal(got, want) {
						t.Fatalf("owner placement epoch=%d path=%d branch=%t", cfg.EpochSize, length, branch)
					}
					logical, err := s.logicalKey(got)
					if err != nil || !bytes.Equal(logical, key[:]) {
						t.Fatalf("round trip: %x %v", logical, err)
					}
					bad := bytes.Clone(got)
					bad[end/8+1] ^= 1
					if _, err := s.logicalKey(bad); err == nil {
						t.Fatal("accepted corrupt owner tail")
					}
				}
			}
		}
	}
	for _, k := range [][]byte{append([]byte{'c'}, make([]byte, 32)...), append([]byte{'a'}, make([]byte, 32)...), append([]byte{'o'}, make([]byte, 64)...), []byte("SnapshotJournal")} {
		got, err := s.encodeKey(k)
		if err != nil || !bytes.Equal(got, k) {
			t.Fatal("changed non-trie key", err)
		}
		got, err = s.logicalKey(k)
		if err != nil || !bytes.Equal(got, k) {
			t.Fatal("decoded non-trie key", err)
		}
	}
}

func TestReplayFullOwnerBatch(t *testing.T) {
	cfg := replayChainConfig("Outward").Replay
	cfg.OwnerKeyBytes, cfg.PathOverflowSimStorage = 32, 2
	owner := common.HexToHash("0x123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef012")
	registry := testOwnerKeys{}
	cfg.OwnerKeys = registry
	raw, replayed := memorydb.New(), memorydb.New()
	defer raw.Close()
	defer replayed.Close()
	s := &replayPathSuffixStore{raw, cfg}
	k, err := cfg.NodeKey(common.TrieNodeContext{Owner: owner, Path: []byte{1, 2, 3, 0, 0}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(k[:], []byte{1}); err == nil || raw.Len() != 0 {
		t.Fatal("unregistered owner reached DB")
	}
	registry.Register([]common.Hash{owner})
	if err := s.Put(k[:], []byte{1}); err != nil {
		t.Fatal(err)
	}
	physical, _ := s.encodeKey(k[:])
	if len(physical) != 54 {
		t.Fatal("wrong combined key size", len(physical))
	}
	if found, _ := raw.Has(physical); !found {
		t.Fatal("missing physical key")
	}
	if found, _ := raw.Has(k[:]); found {
		t.Fatal("stored logical key")
	}
	if got, err := s.Get(k[:]); err != nil || !bytes.Equal(got, []byte{1}) {
		t.Fatal("logical read", err)
	}
	b := s.NewBatch()
	defer b.Close()
	if err := b.Delete(k[:]); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(k[:], []byte{2}); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(); err != nil {
		t.Fatal(err)
	}
	if err := b.Replay(replayed); err != nil {
		t.Fatal(err)
	}
	if got, err := replayed.Get(k[:]); err != nil || !bytes.Equal(got, []byte{2}) {
		t.Fatal("batch replay", err)
	}
	if err := s.Delete(k[:]); err != nil {
		t.Fatal(err)
	}
	if found, err := s.Has(k[:]); err != nil || found {
		t.Fatal("delete", err)
	}
	b.Reset()
	if err := b.Put(k[:], []byte{3}); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(k[:]); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(); err != nil {
		t.Fatal(err)
	}
	if raw.Len() != 0 {
		t.Fatal("batch delete left key")
	}
}

func TestReplayFullOwnerConfig(t *testing.T) {
	cfg := replayChainConfig("Outward").Replay
	cfg.StateOnly = true
	base := cfg.PersistenceID()
	cfg.OwnerKeyBytes = 12
	if cfg.PersistenceID() != base {
		t.Fatal("default changes existing compatibility")
	}
	cfg.OwnerKeyBytes = 32
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.PersistenceID() == base {
		t.Fatal("full owner format not recorded")
	}
	cfg.OwnerIDMode = "sequential"
	if cfg.Validate() == nil {
		t.Fatal("accepted incompatible owner modes")
	}
	cfg.OwnerIDMode = "prefix"
	cfg.OwnerKeyBytes = 20
	if cfg.Validate() == nil {
		t.Fatal("accepted invalid width")
	}
	cfg.OwnerKeyBytes = 32
	cfg.KeyScheme = "H"
	if cfg.Validate() == nil {
		t.Fatal("accepted H")
	}
}
