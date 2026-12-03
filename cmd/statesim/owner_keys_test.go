package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestFullOwnerRegistry(t *testing.T) {
	p := filepath.Join(t.TempDir(), ownerIDFilename)
	r, err := openOwnerLog(p, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	a, b := common.Hash{1, 31: 0xab}, common.Hash{2, 31: 0xcd}
	if err := r.Register([]common.Hash{b, a, a}); err != nil {
		t.Fatal(err)
	}
	cp, err := r.Sync()
	if err != nil {
		t.Fatal(err)
	}
	c := common.Hash{3}
	if err := r.Register([]common.Hash{c}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Sync(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r, err = openOwnerLog(p, cp, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, owner := range []common.Hash{a, b} {
		if got, ok := r.ResolvePrefix([12]byte(owner[:12])); !ok || got != owner {
			t.Fatal("lost actual owner after reopen")
		}
	}
	if _, ok := r.ResolvePrefix([12]byte(c[:12])); ok {
		t.Fatal("uncheckpointed owner retained")
	}
	if n, size, err := r.Stats(); err != nil || n != 2 || size != int64(len(ownerIDHeader)+2*ownerIDRecordSize) {
		t.Fatal("registry accounting", n, size, err)
	}
	if info, err := os.Stat(p); err != nil || info.Size() != int64(len(ownerIDHeader)+2*ownerIDRecordSize) {
		t.Fatal("uncheckpointed tail retained")
	}
	collision := a
	collision[31] ^= 1
	if err := r.Register([]common.Hash{collision}); err == nil {
		t.Fatal("accepted colliding owner prefix")
	}
	if _, err := r.Sync(); err == nil {
		t.Fatal("published checkpoint after collision")
	}
	// Collisions within one registration batch must also fail before hashing.
	r2, err := openOwnerLog(filepath.Join(t.TempDir(), ownerIDFilename), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if err := r2.Register([]common.Hash{collision, a}); err == nil {
		t.Fatal("accepted same-batch collision")
	}
}
