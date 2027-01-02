package safety

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// maxDevices4K bounds the phones one viewer can list.
const maxDevices4K = 50

// ErrDevices4KOff is returned when the owner does not let this viewer allow 4K.
var ErrDevices4KOff = errors.New("the server owner turned this off")

func validateDevices4K(ids []string) error {
	if len(ids) > maxDevices4K {
		return fmt.Errorf("too many 4K devices")
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > 512 {
			return fmt.Errorf("invalid 4K device")
		}
	}
	return nil
}

// Device4KAllowed reports whether the viewer allowed 4K on the device known by
// any of ids, and the owner lets them.
func (s *Service) Device4KAllowed(viewerID int64, ids ...string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.policies[viewerID]
	if p.Devices4KOff || len(p.Devices4K) == 0 {
		return false
	}
	return slices.ContainsFunc(ids, func(id string) bool { return id != "" && slices.Contains(p.Devices4K, id) })
}

// SetDevice4K saves the viewer's own choice for one device. Turning it off
// always works.
func (s *Service) SetDevice4K(ctx context.Context, viewerID int64, id string, allow bool) error {
	return s.Patch(ctx, viewerID, func(p *Policy) error {
		if allow && p.Devices4KOff {
			return ErrDevices4KOff
		}
		p.Devices4K = slices.DeleteFunc(slices.Clone(p.Devices4K), func(have string) bool { return have == id })
		if allow {
			p.Devices4K = append(p.Devices4K, id)
		}
		return nil
	})
}
