package transport

import (
	"bufio"
	"context"
	stdtls "crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"

	"golang.org/x/net/proxy"
)

func (c *Client) dial(ctx context.Context, req *Request) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, c.opts.DialTimeout)
	defer cancel()
	target := hostPort(req.URL)
	if req.Proxy == nil {
		return c.dialDirect(ctx, target, req.Addresses)
	}
	if req.ProxyTarget != "" {
		target = req.ProxyTarget
	}
	switch req.Proxy.Scheme {
	case "http", "https":
		return c.dialConnect(ctx, req, target)
	case "socks5", "socks5h":
		return c.dialSOCKS(ctx, req, target)
	}
	return nil, &Error{Code: "ERR_INVALID_PROXY", Err: fmt.Errorf("unsupported proxy scheme %q", req.Proxy.Scheme)}
}

func (r *Request) validateProxyTarget() error {
	if r.ProxyTarget == "" {
		return nil
	}
	address, err := netip.ParseAddrPort(r.ProxyTarget)
	_, port, _ := net.SplitHostPort(hostPort(r.URL))
	originPort, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || address.Addr().Zone() != "" ||
		address.Port() == 0 || uint64(address.Port()) != originPort || r.Proxy == nil {
		return &Error{Code: "ERR_INVALID_PROXY", Err: errors.New("proxy target must be a literal IP and the origin port")}
	}
	return nil
}

func (r *Request) dialProxy(ctx context.Context, network, addr string) (net.Conn, error) {
	if r.ProxyDialContext != nil {
		return r.ProxyDialContext(ctx, network, addr)
	}
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

type contextDialerFunc func(context.Context, string, string) (net.Conn, error)

func (f contextDialerFunc) Dial(network, addr string) (net.Conn, error) {
	return f(context.Background(), network, addr)
}

func (f contextDialerFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

// Given addresses are the only ones used, so DNS can't move the connection
// after they were vetted.
func (c *Client) dialDirect(ctx context.Context, target string, addresses []string) (net.Conn, error) {
	var d net.Dialer
	if len(addresses) == 0 {
		return d.DialContext(ctx, "tcp", target)
	}
	_, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	var firstErr error
	for _, ip := range addresses {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, firstErr
}

func (c *Client) dialConnect(ctx context.Context, req *Request, target string) (net.Conn, error) {
	proxyURL := req.Proxy
	conn, err := req.dialProxy(ctx, "tcp", hostPort(proxyURL))
	if err != nil {
		return nil, err
	}
	if proxyURL.Scheme == "https" {
		tlsConn := stdtls.Client(conn, &stdtls.Config{ServerName: proxyURL.Hostname(), RootCAs: c.opts.RootCAs, InsecureSkipVerify: c.opts.InsecureSkipVerify})
		handshakeCtx, cancel := req.handshakeContext(ctx)
		err := tlsConn.HandshakeContext(handshakeCtx)
		cancel()
		if err != nil {
			conn.Close()
			return nil, err
		}
		conn = tlsConn
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	head := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + password))
		head += "Proxy-Authorization: Basic " + credentials + "\r\n"
	}
	if _, err := conn.Write([]byte(head + "\r\n")); err != nil {
		conn.Close()
		return nil, err
	}
	reader := &io.LimitedReader{R: conn, N: req.responseHeaderLimit()}
	br := bufio.NewReader(reader)
	// The tunnel follows the answer, so its body is never read, even when an
	// older Go proxy announces a chunked one.
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		if reader.N <= 0 {
			return nil, errResponseHeadersTooLarge
		}
		return nil, err
	}
	if resp.StatusCode == http.StatusProxyAuthRequired {
		conn.Close()
		return nil, &Error{Code: "ERR_PROXY_AUTH", Err: errors.New("Proxy authentication required")}
	}
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, &Error{Code: "ERR_PROXY", Err: fmt.Errorf("proxy refused the tunnel: %s", resp.Status)}
	}
	if br.Buffered() > 0 {
		conn.Close()
		return nil, &Error{Code: "ERR_PROXY", Err: errors.New("proxy sent data before the tunnel opened")}
	}
	return conn, nil
}

// Without a pinned target, both schemes let the proxy resolve the origin.
func (c *Client) dialSOCKS(ctx context.Context, req *Request, target string) (net.Conn, error) {
	proxyURL := req.Proxy
	var auth *proxy.Auth
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		auth = &proxy.Auth{User: proxyURL.User.Username(), Password: password}
	}
	address := proxyURL.Host
	if proxyURL.Port() == "" {
		address = net.JoinHostPort(proxyURL.Hostname(), "1080")
	}
	dialer, err := proxy.SOCKS5("tcp", address, auth, contextDialerFunc(req.dialProxy))
	if err != nil {
		return nil, err
	}
	return dialer.(proxy.ContextDialer).DialContext(ctx, "tcp", target)
}
