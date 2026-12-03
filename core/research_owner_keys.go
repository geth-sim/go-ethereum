package core

import (
	"errors"
	"fmt"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
)

// Bit offset immediately after the storage owner's 96-bit prefix, or -1 for
// account/code/snapshot keys. Outward fields are not necessarily byte aligned.
func (s *replayPathSuffixStore) ownerKeyPosition(key []byte) int {
	if s.config.OwnerKeyBytes != 32 || len(key) < 32 {
		return -1
	}
	pos := 34
	switch key[0] >> 6 {
	case 0:
		pos -= bits.Len64(s.config.EpochSize - 1)
	case 2:
	default:
		return -1
	}
	if pathSuffixNibble(key, pos) != 15 {
		return -1
	}
	return pos + 4 + 96
}

func (s *replayPathSuffixStore) fullOwner(key []byte, end int) (common.Hash, error) {
	var prefix [12]byte
	for i := range prefix {
		pos := end - 96 + i*8
		prefix[i] = pathSuffixNibble(key, pos)<<4 | pathSuffixNibble(key, pos+4)
	}
	if s.config.OwnerKeys != nil {
		if owner, ok := s.config.OwnerKeys.ResolvePrefix(prefix); ok {
			return owner, nil
		}
	}
	return common.Hash{}, fmt.Errorf("unregistered storage owner prefix %x", prefix)
}

func (s *replayPathSuffixStore) encodeKey(key []byte) ([]byte, error) {
	physical := s.physicalKey(key)
	end := s.ownerKeyPosition(key)
	if end < 0 || len(key) != 32 {
		return physical, nil
	}
	owner, err := s.fullOwner(key, end)
	if err != nil {
		return nil, err
	}
	// Preserve all fields after the owner and any path suffix, shifting them
	// by exactly 160 bits. No hashing, random padding or node-value changes.
	i, shift := end/8, uint(end%8)
	out := make([]byte, len(physical)+20)
	copy(out, physical[:i])
	copy(out[i+20:], physical[i:])
	if shift == 0 {
		copy(out[i:], owner[12:])
	} else {
		out[i] = physical[i] & (0xff << (8 - shift))
		for j, b := range owner[12:] {
			out[i+j] |= b >> shift
			out[i+j+1] = b << (8 - shift)
		}
		out[i+20] |= physical[i] & (0xff >> shift)
	}
	return out, nil
}

func (s *replayPathSuffixStore) logicalKey(key []byte) ([]byte, error) {
	if end := s.ownerKeyPosition(key); end >= 0 {
		if len(key) < 52 {
			return nil, errors.New("truncated full-owner DB key")
		}
		owner, err := s.fullOwner(key, end)
		if err != nil {
			return nil, err
		}
		i, shift := end/8, uint(end%8)
		for j, want := range owner[12:] {
			got := key[i+j] << shift
			if shift != 0 {
				got |= key[i+j+1] >> (8 - shift)
			}
			if got != want {
				return nil, errors.New("DB key owner differs from owner registry")
			}
		}
		out := make([]byte, len(key)-20)
		copy(out, key[:i])
		copy(out[i:], key[i+20:])
		if shift != 0 {
			out[i] = key[i]&(0xff<<(8-shift)) | key[i+20]&(0xff>>shift)
		}
		key = out
	}
	return s.pathLogicalKey(key)
}
