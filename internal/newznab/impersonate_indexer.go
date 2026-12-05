package newznab

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/AIOStreams/impersonate/profile"
	"github.com/AIOStreams/impersonate/transport"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"golang.org/x/net/http/httpguts"
)

// A single backend serves opted-in indexers. The adapter scopes each
// request to a fresh socket, including HTTP/2.
var sharedImpersonate = sync.OnceValue(func() *impersonateHTTPTransport {
	return newImpersonateHTTPTransport(nil)
})

type impersonateHTTPTransport struct {
	client *transport.Client
}

func newImpersonateHTTPTransport(roots *x509.CertPool) *impersonateHTTPTransport {
	return &impersonateHTTPTransport{client: transport.New(transport.Options{RootCAs: roots})}
}

func (c *Client) useImpersonate(req *http.Request) bool {
	return useIndexerImpersonate(c.Config(), req)
}

func useIndexerImpersonate(cfg config.Indexer, req *http.Request) bool {
	if cfg.ImpersonateProfile() == "" || cfg.UsesBackend() {
		return false
	}
	origin, err := url.Parse(strings.TrimSpace(cfg.URL))
	return err == nil && origin.Scheme == req.URL.Scheme &&
		safefetch.SameOrigin(cfg.URL, req.URL.String())
}

func (t *impersonateHTTPTransport) roundTripProfile(req *http.Request, route safefetch.IndexerRoute, selected *profile.Profile) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody {
		req.Body.Close()
		return nil, errors.New("impersonate: indexer requests must have an empty body")
	}
	if req.Method != http.MethodGet || req.ContentLength != 0 || len(req.TransferEncoding) != 0 || len(req.Trailer) != 0 {
		return nil, errors.New("impersonate: indexer requests must be plain GETs")
	}
	if req.URL.User != nil || req.URL.Opaque != "" || !httpguts.ValidHostHeader(req.URL.Host) ||
		(req.Host != "" && req.Host != req.URL.Host) || len(route.Addresses) == 0 {
		return nil, errors.New("impersonate: invalid indexer request authority")
	}
	if strings.ContainsAny(req.URL.RawQuery, " \t\r\n") || strings.ContainsFunc(req.URL.RawQuery, unicode.IsControl) {
		return nil, errors.New("impersonate: invalid request query")
	}
	fields, err := impersonateHeaders(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(req.Context())
	var proxyTarget string
	if route.Proxy != nil {
		port := req.URL.Port()
		if port == "" {
			port = "80"
			if req.URL.Scheme == "https" {
				port = "443"
			}
		}
		proxyTarget = net.JoinHostPort(route.Addresses[0], port)
	}
	if route.ForwardHTTP != nil {
		version := "HTTP/1.1"
		if selected.HTTP10 {
			version = "HTTP/1.0"
		}
		response, err := route.ForwardHTTP(req.WithContext(ctx), version)
		if err != nil {
			cancel()
			return nil, err
		}
		response.Body = &impersonateBody{ReadCloser: response.Body, ctx: ctx, cancel: cancel}
		return response, nil
	}
	response, err := t.client.Do(ctx, &transport.Request{
		Profile: selected, SingleUse: true, URL: req.URL, Method: req.Method, Header: fields,
		Addresses: route.Addresses, Proxy: route.Proxy, ProxyTarget: proxyTarget,
		ProxyDialContext:       route.ProxyDial,
		TLSHandshakeTimeout:    route.TLSHandshakeTimeout,
		ResponseHeaderTimeout:  route.ResponseHeaderTimeout,
		MaxResponseHeaderBytes: route.MaxResponseHeaderBytes,
	})
	if err != nil {
		contextErr := ctx.Err()
		cancel()
		if contextErr != nil {
			return nil, contextErr
		}
		var wireErr *transport.Error
		if errors.As(err, &wireErr) && wireErr.Code == "ETIMEDOUT" {
			return nil, context.DeadlineExceeded
		}
		return nil, errors.New("impersonate: indexer request failed")
	}
	if response.StatusCode == http.StatusSwitchingProtocols {
		cancel()
		response.Body.Close()
		return nil, errors.New("impersonate: indexer protocol upgrade refused")
	}
	headers := make(http.Header)
	for _, field := range response.Header {
		headers.Add(field[0], field[1])
	}
	length := int64(-1)
	if n, err := strconv.ParseInt(headers.Get("Content-Length"), 10, 64); err == nil && n >= 0 {
		length = n
	}
	proto, minor := "HTTP/1.0", 0
	if response.Protocol == "http/1.1" {
		proto, minor = "HTTP/1.1", 1
	}
	major := 1
	if response.Protocol == "h2" {
		proto, major, minor = "HTTP/2.0", 2, 0
	}
	return &http.Response{
		Status:     strings.TrimSpace(strconv.Itoa(response.StatusCode) + " " + response.Status),
		StatusCode: response.StatusCode, Proto: proto, ProtoMajor: major, ProtoMinor: minor,
		Header: headers, Body: &impersonateBody{ReadCloser: response.Body, ctx: ctx, cancel: cancel},
		ContentLength: length, Close: true, Request: req,
	}, nil
}

func impersonateHeaders(req *http.Request) ([][2]string, error) {
	names := make([]string, 0, len(req.Header))
	for name := range req.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	var fields [][2]string
	for _, name := range names {
		switch strings.ToLower(name) {
		case "host", "content-length", "transfer-encoding", "trailer", "upgrade", "proxy-authorization", "proxy-connection":
			return nil, errors.New("impersonate: forbidden indexer request header")
		case "connection":
			// NZBGet uses one connection per request.
			continue
		}
		for _, value := range req.Header[name] {
			if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
				return nil, errors.New("impersonate: invalid indexer request header")
			}
			fields = append(fields, [2]string{name, value})
		}
	}
	return fields, nil
}

type impersonateBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel func()
}

func (b *impersonateBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if err != nil && err != io.EOF && b.ctx.Err() != nil {
		return n, b.ctx.Err()
	}
	return n, err
}

func (b *impersonateBody) Close() error {
	// Upstream closes its parsed HTTP body before closing the socket.
	// Cancel first so closing a partial response cannot drain indefinitely.
	b.cancel()
	return b.ReadCloser.Close()
}
