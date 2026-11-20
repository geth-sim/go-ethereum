package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
)

const ownerIDFilename = "owner_ids.log"
const ownerIDHeader = "SIMOID01"
const ownerIDRecordSize = 8 + 32 + 4 // big-endian ID, full owner, CRC32

// The checkpoint authenticates the exact log prefix required by its trie root.
// Anything after this prefix is uncommitted and discarded on recovery.
type ownerIDCheckpoint struct {
	Count  uint64
	Digest common.Hash
}

type ownerIDLog struct {
	mu       sync.RWMutex
	ids      map[common.Hash]uint64
	file     *os.File
	writer   *bufio.Writer
	digest   hash.Hash
	writeErr error
}

func openOwnerIDs(path string, saved *ownerIDCheckpoint) (_ *ownerIDLog, err error) {
	flags := os.O_RDWR
	if saved == nil {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0644)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			f.Close()
		}
	}()
	r := &ownerIDLog{file: f, digest: sha256.New()}
	if saved == nil {
		if _, err := io.WriteString(f, ownerIDHeader); err != nil {
			return nil, err
		}
		r.digest.Write([]byte(ownerIDHeader))
		r.ids = make(map[common.Hash]uint64)
	} else {
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if info.Size() < int64(len(ownerIDHeader)) || saved.Count > uint64((info.Size()-int64(len(ownerIDHeader)))/ownerIDRecordSize) {
			return nil, errors.New("owner ID log is shorter than checkpoint")
		}
		length := int64(len(ownerIDHeader)) + int64(saved.Count)*ownerIDRecordSize
		input := bufio.NewReaderSize(io.TeeReader(io.LimitReader(f, length), r.digest), 64*1024)
		header := make([]byte, len(ownerIDHeader))
		if _, err := io.ReadFull(input, header); err != nil {
			return nil, err
		}
		if string(header) != ownerIDHeader {
			return nil, errors.New("unsupported owner ID log format")
		}
		r.ids = make(map[common.Hash]uint64, saved.Count)
		var record [ownerIDRecordSize]byte
		for id := uint64(1); id <= saved.Count; id++ {
			if _, err := io.ReadFull(input, record[:]); err != nil {
				return nil, err
			}
			if binary.BigEndian.Uint64(record[:8]) != id || binary.BigEndian.Uint32(record[40:]) != crc32.ChecksumIEEE(record[:40]) {
				return nil, fmt.Errorf("corrupt owner ID record %d", id)
			}
			owner := common.BytesToHash(record[8:40])
			if owner == (common.Hash{}) || r.ids[owner] != 0 {
				return nil, fmt.Errorf("duplicate or zero owner at ID %d", id)
			}
			r.ids[owner] = id
		}
		if common.BytesToHash(r.digest.Sum(nil)) != saved.Digest {
			return nil, errors.New("owner ID log does not match checkpoint digest")
		}
		// A crash may leave complete or partial records after the last published
		// checkpoint. Replaying the same blocks assigns those IDs deterministically.
		if err := f.Truncate(length); err != nil {
			return nil, err
		}
		if _, err := f.Seek(length, io.SeekStart); err != nil {
			return nil, err
		}
	}
	r.writer = bufio.NewWriterSize(f, 64*1024)
	return r, nil
}

func (r *ownerIDLog) Register(owners []common.Hash) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr != nil {
		return r.writeErr
	}
	// Filter known IDs before sorting: only newly encountered owners need an
	// ordering decision. The caller supplies a temporary slice.
	unknown := owners[:0]
	for _, owner := range owners {
		if owner == (common.Hash{}) {
			return errors.New("zero owner is reserved for the account trie")
		}
		if r.ids[owner] == 0 {
			unknown = append(unknown, owner)
		}
	}
	sort.Slice(unknown, func(i, j int) bool { return bytes.Compare(unknown[i][:], unknown[j][:]) < 0 })
	for _, owner := range unknown {
		if r.ids[owner] != 0 {
			continue
		}
		id := uint64(len(r.ids)) + 1
		var record [ownerIDRecordSize]byte
		binary.BigEndian.PutUint64(record[:8], id)
		copy(record[8:40], owner[:])
		binary.BigEndian.PutUint32(record[40:], crc32.ChecksumIEEE(record[:40]))
		if _, err := r.writer.Write(record[:]); err != nil {
			r.writeErr = err
			return err
		}
		r.digest.Write(record[:])
		r.ids[owner] = id
	}
	return nil
}

func (r *ownerIDLog) Lookup(owner common.Hash) (uint64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.ids[owner]
	return id, ok
}

// Sync precedes DB sync and checkpoint publication. No per-block fsync or
// whole-map rewrites are required; old IDs are never recycled after deletion.
func (r *ownerIDLog) Sync() (*ownerIDCheckpoint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr == nil {
		r.writeErr = r.writer.Flush()
	}
	if r.writeErr == nil {
		r.writeErr = r.file.Sync()
	}
	if r.writeErr != nil {
		return nil, r.writeErr
	}
	return &ownerIDCheckpoint{Count: uint64(len(r.ids)), Digest: common.BytesToHash(r.digest.Sum(nil))}, nil
}

func (r *ownerIDLog) Close() error { return r.file.Close() }

// Flush userspace buffering for a size sample, without forcing durable I/O.
func (r *ownerIDLog) Stats() (uint64, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr == nil {
		r.writeErr = r.writer.Flush()
	}
	if r.writeErr != nil {
		return 0, 0, r.writeErr
	}
	info, err := r.file.Stat()
	if err != nil {
		return 0, 0, err
	}
	return uint64(len(r.ids)), info.Size(), nil
}
