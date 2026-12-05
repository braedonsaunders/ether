# Impersonate v0.1.2

This module contains Impersonate's `profile`, `transport` and `internal/hpackenc`
packages, plus the upstream module files and MIT license. The pinned release is
[v0.1.2](https://github.com/AIOStreams/impersonate/tree/v0.1.2) at commit
`8e444db38f32f0c98fd1fb87819576a01065bfc8`.

Ether's transport uses the following local adaptations:

- `Request.ProxyTarget` accepts a validated literal IP at the origin's port
  for HTTP CONNECT and SOCKS5. The URL still supplies the TLS server name and
  HTTP authority. A pinned target is part of the proxy connection pool key.
- `Request.ProxyDialContext` carries the caller's dial function for the first
  TCP hop to the proxy. The tunnel and its authentication remain in Impersonate.
- `Request.TLSHandshakeTimeout` applies separately to the proxy and origin TLS
  handshakes, within the calling context and the dial timeout for the proxy.
- HTTP/1 origin headers have a shared 10 MiB default limit across informational
  and final responses. `Request.MaxResponseHeaderBytes` overrides the limit and
  also applies to the proxy's CONNECT response. `Request.ResponseHeaderTimeout`
  bounds HTTP/1 origin headers while the caller's context covers the body.
- The HTTP/1.0 profile has request-local pool state. It opens a new connection
  for each request and leaves no permanent pool key in the client.

`go test ./...` from this directory runs the local pipe fixtures for these
adaptations. Reapply and verify these patches when updating the pinned release.


Ether uses `Request.SingleUse` for selected profiles. It closes the socket on response close or cancellation and never shares an HTTP/2 connection across requests. The local HTTP/2 changes retain response-header limits and avoid dynamically indexing sensitive authorization and cookie headers on single-use requests.
