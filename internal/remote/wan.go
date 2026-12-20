package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// DefaultWANEndpoints are queried in order. The first is the endpoint PMS
// itself uses (GET https://v4.plex.tv/pms/:/ip in observed PMS traffic);
// the rest are well-known plain-text fallbacks.
var DefaultWANEndpoints = []string{
	"https://v4.plex.tv/pms/:/ip",
	"https://api.ipify.org",
	"https://icanhazip.com",
	"https://ifconfig.me/ip",
}

// WANDetector finds this network's public IPv4 address.
type WANDetector struct {
	Endpoints     []string
	Client        *http.Client
	Logger        *slog.Logger
	observeDirect bool
}

// NewWANDetector returns a detector over endpoints (DefaultWANEndpoints when
// empty) with a short per-request timeout.
func NewWANDetector(client *http.Client, logger *slog.Logger, endpoints ...string) *WANDetector {
	observeDirect := client == nil && len(endpoints) == 0
	if len(endpoints) == 0 {
		endpoints = DefaultWANEndpoints
	}
	if client == nil {
		client = egress.Client(egress.CapDirect, 10*time.Second)
	}
	if observeDirect {
		tr := client.Transport.(*http.Transport)
		proxy := tr.Proxy
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			route, err := proxy(req)
			if observation, ok := req.Context().Value(wanRouteKey{}).(*wanRoute); ok {
				observation.checked.Store(true)
				if route != nil || err != nil {
					observation.proxied.Store(true)
				}
			}
			return route, err
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &WANDetector{Endpoints: endpoints, Client: client, Logger: logger, observeDirect: observeDirect}
}

// ErrNoWANIP is returned when no endpoint produced a public address.
var ErrNoWANIP = errors.New("remote: could not detect public IP")

// Detect returns the first public IP any endpoint reports.
func (d *WANDetector) Detect(ctx context.Context) (net.IP, error) {
	ip, _, err := d.DetectWithDirectRoute(ctx)
	return ip, err
}

type wanRouteKey struct{}

type wanRoute struct {
	checked, proxied atomic.Bool
}

// DetectWithDirectRoute also reports whether the existing lookup used a direct
// HTTPS route to a built-in endpoint. Custom clients and URLs cannot attest it.
func (d *WANDetector) DetectWithDirectRoute(ctx context.Context) (net.IP, bool, error) {
	var errs []error
	for _, ep := range d.Endpoints {
		ip, direct, err := d.query(ctx, ep)
		if err == nil {
			return ip, direct, nil
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		d.Logger.Debug("wan ip endpoint failed", "endpoint", ep, "err", err)
		errs = append(errs, fmt.Errorf("%s: %w", ep, err))
	}
	return nil, false, errors.Join(append([]error{ErrNoWANIP}, errs...)...)
}

func (d *WANDetector) query(ctx context.Context, endpoint string) (net.IP, bool, error) {
	var route wanRoute
	if d.observeDirect {
		ctx = context.WithValue(ctx, wanRouteKey{}, &route)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "text/plain, application/json;q=0.9")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := d.Client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return nil, false, err
	}
	ip := parseIPBody(body)
	if ip == nil {
		return nil, false, fmt.Errorf("no IP in response %q", truncate(string(body), 64))
	}
	if !IsPublicIP(ip) {
		return nil, false, fmt.Errorf("endpoint returned non-public address %s", ip)
	}
	direct := d.observeDirect && route.checked.Load() && !route.proxied.Load() &&
		req.URL.Scheme == "https" && resp.Request != nil && resp.Request.URL.String() == ep
	return ip, direct, nil
}

func parseIPBody(body []byte) net.IP {
	s := strings.TrimSpace(string(body))
	if strings.HasPrefix(s, "{") {
		var v struct {
			IP      string `json:"ip"`
			Address string `json:"address"`
		}
		if json.Unmarshal(body, &v) == nil {
			if v.IP == "" {
				v.IP = v.Address
			}
			s = v.IP
		}
	}
	ip := net.ParseIP(strings.TrimSpace(s))
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return textclip.Bytes(s, n) + "..."
}
