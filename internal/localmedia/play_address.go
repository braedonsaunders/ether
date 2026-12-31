package localmedia

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/webfolder"
)

// addressUse is one setting of a folder's address.
type addressUse struct {
	number int64
	ctx    context.Context // ends when the owner changes the address
	end    context.CancelFunc
}

type addressUses struct {
	mu     sync.Mutex
	number int64 // of the last setting
	roots  map[int64]*addressUse
}

// addressNow is the present setting of a folder. It is taken before a look at
// what is stored: a change after that ends it.
func (s *Service) addressNow(root int64) *addressUse {
	u := &s.addresses
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.now(root)
}

// addressGrant is for an address that the owner has typed.
func (s *Service) addressGrant(root int64) webfolder.Grant {
	use := s.addressNow(root)
	return webfolder.Grant{Number: use.number, Until: use.ctx}
}

func (u *addressUses) now(root int64) *addressUse {
	use := u.roots[root]
	if use == nil {
		u.number++
		use = &addressUse{number: u.number}
		use.ctx, use.end = context.WithCancel(context.Background())
		if u.roots == nil {
			u.roots = make(map[int64]*addressUse)
		}
		u.roots[root] = use
	}
	return use
}

// endAddress ends the present setting of a folder's address, so that its login is
// not sent any more.
func (s *Service) endAddress(root int64) {
	u := &s.addresses
	u.mu.Lock()
	defer u.mu.Unlock()
	if use := u.roots[root]; use != nil {
		use.end()
		delete(u.roots, root)
	}
}
