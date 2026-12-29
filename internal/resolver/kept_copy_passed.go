package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/vault"
)

// KeptCopyPassed forgets every failure noted about a kept Usenet copy after a check
// found it whole. What an owner blocked stays blocked.
func (s *Service) KeptCopyPassed(ctx context.Context, key vault.Key) error {
	// A Play before the check may still be writing its failure down.
	if err := s.flushBookkeeping(ctx); err != nil {
		return err
	}
	keys, err := s.copyKeys(ctx, string(key))
	if err != nil {
		return err
	}
	return s.forgetCopyFailures(ctx, string(key), keys)
}
