//go:build gls254 && cgo && amd64

package trie

import (
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/trie/incauth"
)

func TestGLSNodeMemo(t *testing.T) {
	s, err := incauth.NewScheme(incauth.GLS254, incauth.Storage)
	if err != nil {
		t.Fatal(err)
	}
	var children [16]incauth.Child
	children[0] = incauth.Child{Present: true, C: incauth.Commitment{1}}
	children[1] = incauth.Child{Present: true, C: incauth.Commitment{2}}
	raw, want, err := s.Build(children)
	if err != nil {
		t.Fatal(err)
	}
	a := &nodeAuth{state: raw, deferred: true}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if got, err := a.commitment(new(fullNode), s, true); err != nil || got != want {
					t.Errorf("concurrent memo: %x %v", got, err)
				}
			}
		}()
	}
	wg.Wait()
	if a.memo.Load() == nil {
		t.Fatal("verified branch was not retained")
	}
	bad := &nodeAuth{state: make([]byte, 32), deferred: true}
	bad.state[15] = 128 // Noncanonical field element.
	if _, err := bad.commitment(new(fullNode), s, true); err == nil || bad.memo.Load() != nil {
		t.Fatal("invalid input entered the memo")
	}
}
