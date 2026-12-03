package state

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// Allocate new storage owners before launching any hashing workers. The registry
// sorts new owners, so Go map iteration and worker scheduling cannot change IDs.
func (s *StateDB) registerReplayOwners() error {
	cfg := s.db.TrieDB().ReplayConfig()
	if cfg == nil || (cfg.OwnerIDMode != "sequential" && cfg.OwnerKeyBytes != 32) {
		return nil
	}
	var registry interface{ Register([]common.Hash) error } = cfg.OwnerIDs
	if cfg.OwnerKeyBytes == 32 {
		registry = cfg.OwnerKeys
	}
	if registry == nil {
		return errors.New("owner registry is not open")
	}
	var owners []common.Hash
	for addr, op := range s.mutations {
		if !op.applied && !op.isDelete() {
			if obj := s.stateObjects[addr]; len(obj.uncommittedStorage) > 0 {
				owners = append(owners, obj.addrHash())
			}
		}
	}
	return registry.Register(owners)
}
