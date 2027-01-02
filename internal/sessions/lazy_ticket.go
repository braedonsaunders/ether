package sessions

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// EnableLazyDirectTickets defers admission of direct-file capabilities to
// the first media GET. The surface must use a persistent, cluster-wide key.
func EnableLazyDirectTickets(issuer frontend.LazyStreams, key []byte) error {
	s, ok := issuer.(*lazyStreams)
	if !ok || len(key) == 0 {
		return errors.New("sessions: missing direct ticket dependency")
	}
	sum := sha256.Sum256(key)
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return err
	}
	s.directTickets, err = cipher.NewGCMWithRandomNonce(block)
	return err
}

// EnableMediaBrowserDirectTickets also binds the item-scoped version resolver
// for exact versions offered on quiet metadata reads.
func EnableMediaBrowserDirectTickets(issuer frontend.LazyStreams, versions frontend.VersionHandles, key []byte) error {
	listed, ok := versions.(frontend.ListedVersionHandles)
	if !ok {
		return core.ErrNotAvailable
	}
	if err := EnableLazyDirectTickets(issuer, key); err != nil {
		return err
	}
	issuer.(*lazyStreams).listedTicketVersions = listed
	return nil
}

// EnableStatelessLazyLinks issues capabilities whose lifetime needs no row.
func EnableStatelessLazyLinks(issuer frontend.LazyStreams, key []byte) error {
	if err := EnableLazyDirectTickets(issuer, key); err != nil {
		return err
	}
	s := issuer.(*lazyStreams)
	s.statelessLinks = true
	s.ttl = statelessLinkTTL
	return nil
}

// statelessLinkTTL is how long a stateless link may start a playback: a long
// film with its pauses, also after Ether or the app was started again.
const statelessLinkTTL = 24 * time.Hour

// linkOver reports that a link's own end has come. No row carries a later end
// for a stateless link, so that end only limits a start (mayOutliveLink).
// A channel list and an Xtream login are kept by the app and opened for as
// long as their credential lives. Every request asks for that credential, so
// their links have no end of their own, also those issued with one.
func (s *lazyStreams) linkOver(expires int64) bool {
	if s.statelessLinks && (s.protocol == "m3u" || s.protocol == "xtream") {
		return false
	}
	return expires <= s.broker.deps.Now().UnixMilli()
}

// mayOutliveLink reports a playback that runs under a stateless link. It goes
// on past the link's end; every request still asks for the credential, the
// viewer and their limits.
func (s *lazyStreams) mayOutliveLink(binding string) bool {
	if !s.statelessLinks {
		return false
	}
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	id := s.broker.lazySessions[binding].id
	return id != "" && s.broker.sessions[id] != nil
}

const lazyDirectPrefix = "lt1_"
const lazyLinkPrefix = "ll1_"

func (s *lazyStreams) ticketBinding(prefix string) []byte {
	if prefix == lazyLinkPrefix {
		return []byte(prefix + string(s.protocol))
	}
	return []byte(s.protocol)
}

type lazyDirectTicket struct {
	Viewer    int64
	Reference string
	Binding   string `json:",omitempty"`
	Peer      string `json:",omitempty"`
	Request   json.RawMessage
	Expires   int64
}

func (s *lazyStreams) sealDirectTicket(prefix string, ticket lazyDirectTicket) (string, error) {
	raw, err := json.Marshal(ticket)
	if err != nil || len(raw) > 80<<10 {
		return "", core.ErrNotAvailable
	}
	sealed := s.directTickets.Seal(nil, nil, raw, s.ticketBinding(prefix))
	return prefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (s *lazyStreams) openDirectTicket(prefix, token string) (lazyDirectTicket, error) {
	var ticket lazyDirectTicket
	token = strings.TrimPrefix(token, prefix)
	if len(token) > base64.RawURLEncoding.EncodedLen((80<<10)+s.directTickets.Overhead()) {
		return ticket, core.ErrNotFound
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || base64.RawURLEncoding.EncodeToString(sealed) != token {
		return ticket, core.ErrNotFound
	}
	raw, err := s.directTickets.Open(nil, nil, sealed, s.ticketBinding(prefix))
	if err != nil || json.Unmarshal(raw, &ticket) != nil || ticket.Viewer <= 0 || ticket.Reference == "" {
		return lazyDirectTicket{}, core.ErrNotFound
	}
	return ticket, nil
}
