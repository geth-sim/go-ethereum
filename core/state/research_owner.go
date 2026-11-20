package state

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// Allocate new storage owners before launching any hashing workers. The registry
// sorts new owners, so Go map iteration and worker scheduling cannot change IDs.
func (s *StateDB) registerReplayOwners() error {
	cfg := s.db.TrieDB().ReplayConfig()
	if cfg == nil || cfg.OwnerIDMode != "sequential" {
		return nil
	}
	if cfg.OwnerIDs == nil {
		return errors.New("sequential owner registry is not open")
	}
	var owners []common.Hash
	for addr, op := range s.mutations {
		if !op.applied && !op.isDelete() {
			if obj := s.stateObjects[addr]; len(obj.uncommittedStorage) > 0 {
				owners = append(owners, obj.addrHash())
			}
		}
	}
	return cfg.OwnerIDs.Register(owners)
}
