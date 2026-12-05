// Package profile holds each impersonated client's ClientHello, HTTP/2 setup
// and header encoding, as recorded from the real client.
package profile

import (
	"sort"
	"time"

	tls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"

	"github.com/AIOStreams/impersonate/internal/hpackenc"
)

type Profile struct {
	Name string
	// Called per connection: GREASE and extension order are drawn inside.
	Hello func() *tls.ClientHelloSpec
	// The ClientHello record's version when it isn't TLS 1.0.
	RecordVersion  uint16
	ResumeSessions bool
	HTTP10         bool
	IdleTimeout    time.Duration
	// Nil for clients that never offer h2.
	HTTP2 *HTTP2
}

type HTTP2 struct {
	// In the client's order.
	Settings []http2.Setting
	// Sent on stream 0 right after SETTINGS.
	ConnectionWindow uint32
	// 3 for a client that keeps stream 1 for h2c upgrades.
	FirstStreamID uint32
	PseudoHeaders []string
	Priority      *http2.PriorityParam
	// Sent over HTTP/2 only.
	ExtraHeaders [][2]string
	HPACK        hpackenc.Policy
	// Holds the first request until the server's SETTINGS arrive.
	WaitForSettings bool
	// A PING when DATA or HEADERS arrive and none is in flight: four at first,
	// then one every two seconds.
	ProbeRTT bool
	// Returns the bytes read so far to the connection window before each probe.
	ReturnWindowWithProbe bool
	// Window updates go out once 1/WindowUpdateRatio of a window is used; 2 if unset.
	WindowUpdateRatio uint32
	// Doubles a stream's window, up to 16 MB, while the window rather than
	// the round trip limits it.
	ScaleStreamWindow bool
}

func (h *HTTP2) Setting(id http2.SettingID) (uint32, bool) {
	for _, s := range h.Settings {
		if s.ID == id {
			return s.Val, true
		}
	}
	return 0, false
}

var registry = map[string]*Profile{}

func register(profiles ...*Profile) {
	for _, p := range profiles {
		registry[p.Name] = p
	}
}

func Lookup(name string) (*Profile, bool) {
	p, ok := registry[name]
	return p, ok
}

func Names() []string {
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
