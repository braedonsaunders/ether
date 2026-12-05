package transport

import (
	"context"
	"net"

	tls "github.com/refraction-networking/utls"

	"github.com/AIOStreams/impersonate/profile"
)

func (c *Client) handshake(ctx context.Context, conn net.Conn, p *profile.Profile, serverName string) (*tls.UConn, error) {
	if p.RecordVersion != 0 && p.RecordVersion != tls.VersionTLS10 {
		conn = &recordVersionConn{Conn: conn, version: p.RecordVersion}
	}
	config := &tls.Config{
		ServerName:         serverName,
		RootCAs:            c.opts.RootCAs,
		InsecureSkipVerify: c.opts.InsecureSkipVerify,
		ClientSessionCache: c.sessionCache(p),
		OmitEmptyPsk:       true,
	}
	uconn := tls.UClient(conn, config, tls.HelloCustom)
	if err := uconn.ApplyPreset(p.Hello()); err != nil {
		return nil, &Error{Code: "ERR_IMPERSONATE", Err: err}
	}
	if err := uconn.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return uconn, nil
}

// Rewrites the ClientHello record's version, which the transcript doesn't cover.
type recordVersionConn struct {
	net.Conn
	version uint16
	done    bool
}

func (c *recordVersionConn) Write(b []byte) (int, error) {
	if !c.done && len(b) >= 5 && b[0] == 0x16 {
		c.done = true
		patched := append([]byte(nil), b...)
		patched[1], patched[2] = byte(c.version>>8), byte(c.version)
		return c.Conn.Write(patched)
	}
	return c.Conn.Write(b)
}
