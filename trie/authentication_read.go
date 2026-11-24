package trie

import (
	"sync"

	"github.com/ethereum/go-ethereum/trie/incauth"
)

// Cache hits and in-memory nodes stay on the caller. Only unresolved child
// commitments use extra goroutines, with a shared limit across all storage tries.
// No worker mutates the trie; errors are selected in slot order after joining.
func (h *authHasher) branchCommitments(n *fullNode, path []byte) ([16]incauth.Child, error) {
	if !h.trie.replay.MyHashParallelReads || h.trie.replay.Measure || h.trie.replay.AuthWorkers <= 1 {
		var children [16]incauth.Child
		for slot, child := range n.Children[:16] {
			if child == nil {
				continue
			}
			c, err := h.commitment(child, concat(path, byte(slot)))
			if err != nil {
				return children, err
			}
			children[slot] = incauth.Child{Present: true, C: c}
		}
		return children, nil
	}
	return h.parallelBranchCommitments(n, path)
}

func (h *authHasher) parallelBranchCommitments(n *fullNode, path []byte) ([16]incauth.Child, error) {
	var children [16]incauth.Child
	var refs [16]hashNode
	var keys [16][33]byte
	misses := 0
	for slot, child := range n.Children[:16] {
		if child == nil {
			continue
		}
		ref, hashed := child.(hashNode)
		if !hashed {
			c, err := h.commitment(child, concat(path, byte(slot)))
			if err != nil {
				return children, err
			}
			children[slot] = incauth.Child{Present: true, C: c}
			continue
		}
		keys[slot] = h.cacheKey(ref)
		if cache := h.trie.auth.runtime.hashes; cache != nil {
			var c incauth.Commitment
			if value := cache.Get(c[:0], keys[slot][:]); len(value) == len(c) {
				children[slot] = incauth.Child{Present: true, C: c}
				continue
			}
		}
		refs[slot], misses = ref, misses+1
	}
	// Keep cache-hit branches and single misses off the goroutine/WaitGroup
	// allocation path. One cache lookup per referenced child is sufficient.
	if misses < 2 {
		for slot, ref := range refs {
			if ref == nil {
				continue
			}
			c, err := h.readCommitmentMiss(ref, concat(path, byte(slot)), keys[slot])
			children[slot] = incauth.Child{Present: true, C: c}
			return children, err
		}
		return children, nil
	}
	return h.readBranchMisses(children, refs, keys, path)
}

func (h *authHasher) readCommitmentMiss(ref hashNode, path []byte, key [33]byte) (incauth.Commitment, error) {
	if h.trie.auth.runtime.hashes != nil {
		return h.cacheMiss(ref, path, key)
	}
	return h.uncachedCommitment(ref, path)
}

func (h *authHasher) readBranchMisses(children [16]incauth.Child, refs [16]hashNode, keys [16][33]byte, path []byte) ([16]incauth.Child, error) {
	var errs [16]error
	var wg sync.WaitGroup
	slots := h.trie.auth.runtime.readSlots
	for slot, ref := range refs {
		if ref == nil {
			continue
		}
		read := func() {
			c, err := h.readCommitmentMiss(ref, concat(path, byte(slot)), keys[slot])
			children[slot], errs[slot] = incauth.Child{Present: true, C: c}, err
		}
		select {
		case slots <- struct{}{}:
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				read()
			}()
		default:
			read() // Saturated: do useful work without blocking on another worker.
		}
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return children, err
		}
	}
	return children, nil
}
