package match

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/vault"
)

// flakyVault fails one read with a transient database error.
type flakyVault struct {
	vault.Store
	fail string
}

var errBusy = errors.New("database is locked (5) (SQLITE_BUSY)")

func (f flakyVault) ByAlias(ctx context.Context, indexer, id string) (vault.Key, bool, error) {
	if f.fail == "ByAlias" {
		return "", false, errBusy
	}
	return f.Store.ByAlias(ctx, indexer, id)
}
func (f flakyVault) Entry(ctx context.Context, k vault.Key) (vault.Entry, error) {
	if f.fail == "Entry" {
		return vault.Entry{}, errBusy
	}
	return f.Store.Entry(ctx, k)
}
func (f flakyVault) Get(ctx context.Context, k vault.Key) (*vault.Record, error) {
	if f.fail == "Get" {
		return nil, errBusy
	}
	return f.Store.Get(ctx, k)
}
