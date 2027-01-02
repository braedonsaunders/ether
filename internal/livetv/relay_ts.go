package livetv

import (
	"bufio"
	"bytes"
	"io"
)

// relayPackets corrects counters without splicing, dropping bytes or changing
// byte offsets. Keep the state local to this response: HLS pieces can arrive
// out of order, and the same piece can be read more than once.
func relayPackets(body io.Reader) io.Reader {
	return &packetReader{body: bufio.NewReaderSize(body, 32<<10)}
}

type packetReader struct {
	body *bufio.Reader
	tsCounters
	ready int // bytes already checked, including a partially read packet
	plain bool
	err   error
}

func (r *packetReader) Read(p []byte) (int, error) {
	if r.ready == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.plain {
			return r.body.Read(p)
		}
		// Don't wait for a packet on non-TS inputs (keys, fMP4, etc.).
		first, err := r.body.Peek(1)
		if err != nil {
			return 0, err
		}
		if first[0] != 0x47 {
			r.plain = true
			return r.body.Read(p)
		}
		b, err := r.body.Peek(max(tsPacket, r.body.Buffered()))
		if err != nil {
			r.err, r.ready = err, len(b) // preserve a short tail and its read error
		}
		for len(b) >= tsPacket && b[0] == 0x47 {
			r.continuity(b[:tsPacket])
			r.ready += tsPacket
			b = b[tsPacket:]
		}
	}
	n, err := r.body.Read(p[:min(len(p), r.ready)])
	r.ready -= n
	return n, err
}

// A prefetched piece is shared. Leave it intact for other readers and for
// matching the provider's original bytes when the playlist is renewed.
func writeRelayPiece(w io.Writer, b []byte) bool {
	if !isTS(b) {
		n, err := w.Write(b)
		return err == nil && n == len(b)
	}
	n, err := io.Copy(w, relayPackets(bytes.NewReader(b)))
	return err == nil && n == int64(len(b))
}
