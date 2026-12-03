package core

import (
	"errors"
	"fmt"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
)

// replayPathSuffixStore changes only physical Outward keys (path suffix/full owner). Trie references,
// authentication and hashdb caches retain the complete 32-byte locator. Like
// replayStore, iterators/compaction expose physical keys for DB inspection;
// native snapshot/code prefixes are disjoint from both Outward namespaces.
// Only enabled runs install this adapter. Configuration is frozen before use.
type replayPathSuffixStore struct {
	ethdb.KeyValueStore
	config *common.ReplayConfig
}

// layout returns the bit position of the first overflowing nibble and its count.
// Cold and body keys have different bit alignment; fields adjacent to the path
// (epoch offset, version and full path length) must remain intact.
func (s *replayPathSuffixStore) layout(key []byte) (start, count int) {
	if len(key) < common.HashLength {
		return 0, 0
	}
	pos := 34 // body: mode[2] + version[32]
	switch key[0] >> 6 {
	case 0:
		pos = 34 - bits.Len64(s.config.EpochSize-1)
	case 2:
	default:
		return 0, 0
	}
	limit, width := s.config.PathOverflowSimState, 53
	switch pathSuffixNibble(key, pos) {
	case 13:
		pos += 4
	case 15:
		pos += 4 + 96
		limit, width = s.config.PathOverflowSimStorage, 29
	default:
		return 0, 0
	}
	length := int(key[31] & 63)
	if limit == 0 || length <= limit || length > width {
		return 0, 0
	}
	return pos + 4*limit, length - limit
}

func pathSuffixNibble(key []byte, bit int) byte {
	i, shift := bit/8, uint(12-bit%8)
	return byte((uint16(key[i])<<8|uint16(key[i+1]))>>shift) & 15
}

func setPathSuffixNibble(key []byte, bit int, value byte) {
	i, shift := bit/8, uint(12-bit%8)
	v := (uint16(key[i])<<8 | uint16(key[i+1])) &^ (15 << shift)
	v |= uint16(value) << shift
	key[i], key[i+1] = byte(v>>8), byte(v)
}

func (s *replayPathSuffixStore) physicalKey(key []byte) []byte {
	if len(key) != common.HashLength {
		return key
	}
	start, count := s.layout(key)
	if count == 0 {
		return key // no allocation or copying for non-overflowing nodes
	}
	out := make([]byte, common.HashLength+(count+1)/2)
	copy(out, key)
	for i := 0; i < count; i++ {
		out[32+i/2] |= pathSuffixNibble(key, start+4*i) << uint(4-4*(i%2))
		setPathSuffixNibble(out, start+4*i, 0)
	}
	return out
}

// Batch.Replay feeds hashdb's cache cleaner, which must see logical locators,
// not variable-length disk keys. The full path length makes decoding lossless,
// including odd nibble counts and suffixes containing only zeros.
func (s *replayPathSuffixStore) pathLogicalKey(key []byte) ([]byte, error) {
	if len(key) <= common.HashLength {
		return key, nil
	}
	start, count := s.layout(key)
	if count == 0 {
		return key, nil
	}
	if len(key) != common.HashLength+(count+1)/2 || (count%2 != 0 && key[len(key)-1]&15 != 0) {
		return nil, fmt.Errorf("invalid path suffix key %x", key)
	}
	out := append([]byte(nil), key[:32]...)
	for i := 0; i < count; i++ {
		if pathSuffixNibble(key, start+4*i) != 0 {
			return nil, errors.New("path suffix key contains an uncleared inline tail")
		}
		setPathSuffixNibble(out, start+4*i, key[32+i/2]>>uint(4-4*(i%2))&15)
	}
	return out, nil
}

func (s *replayPathSuffixStore) Get(k []byte) ([]byte, error) {
	key, err := s.encodeKey(k)
	if err != nil {
		return nil, err
	}
	return s.KeyValueStore.Get(key)
}
func (s *replayPathSuffixStore) Has(k []byte) (bool, error) {
	key, err := s.encodeKey(k)
	if err != nil {
		return false, err
	}
	return s.KeyValueStore.Has(key)
}
func (s *replayPathSuffixStore) Put(k, v []byte) error {
	key, err := s.encodeKey(k)
	if err != nil {
		return err
	}
	return s.KeyValueStore.Put(key, v)
}
func (s *replayPathSuffixStore) Delete(k []byte) error {
	key, err := s.encodeKey(k)
	if err != nil {
		return err
	}
	return s.KeyValueStore.Delete(key)
}
func (s *replayPathSuffixStore) DeleteRange(_, _ []byte) error {
	return errors.New("range deletion is unsupported in path overflow simulation")
}
func (s *replayPathSuffixStore) NewBatch() ethdb.Batch { return s.NewBatchWithSize(0) }
func (s *replayPathSuffixStore) NewBatchWithSize(size int) ethdb.Batch {
	return &replayPathSuffixBatch{s.KeyValueStore.NewBatchWithSize(size), s}
}

type replayPathSuffixBatch struct {
	ethdb.Batch
	store *replayPathSuffixStore
}

func (b *replayPathSuffixBatch) Put(k, v []byte) error {
	key, err := b.store.encodeKey(k)
	if err != nil {
		return err
	}
	return b.Batch.Put(key, v)
}
func (b *replayPathSuffixBatch) Delete(k []byte) error {
	key, err := b.store.encodeKey(k)
	if err != nil {
		return err
	}
	return b.Batch.Delete(key)
}
func (b *replayPathSuffixBatch) DeleteRange(_, _ []byte) error {
	return errors.New("range deletion is unsupported in path overflow simulation")
}
func (b *replayPathSuffixBatch) Replay(w ethdb.KeyValueWriter) error {
	return b.Batch.Replay(replayPathSuffixWriter{w, b.store})
}

type replayPathSuffixWriter struct {
	ethdb.KeyValueWriter
	store *replayPathSuffixStore
}

func (w replayPathSuffixWriter) Put(k, v []byte) error {
	key, err := w.store.logicalKey(k)
	if err != nil {
		return err
	}
	return w.KeyValueWriter.Put(key, v)
}
func (w replayPathSuffixWriter) Delete(k []byte) error {
	key, err := w.store.logicalKey(k)
	if err != nil {
		return err
	}
	return w.KeyValueWriter.Delete(key)
}
