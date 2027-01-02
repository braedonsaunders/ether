package app

import (
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// slowProxy stands between the servers and PostgreSQL. While slow, everything
// PostgreSQL sends arrives that much later, as from a database that answers
// every step of a statement late.
func slowProxy(t *testing.T, target string) (addr string, slow func(time.Duration)) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var delay atomic.Int64
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				continue
			}
			go func() { _, _ = io.Copy(out, in); out.Close() }()
			type chunk struct {
				data []byte
				due  time.Time
			}
			queue := make(chan chunk, 4096)
			go func() {
				defer close(queue)
				for {
					buf := make([]byte, 32<<10)
					n, err := out.Read(buf)
					if n > 0 {
						queue <- chunk{buf[:n], time.Now().Add(time.Duration(delay.Load()))}
					}
					if err != nil {
						return
					}
				}
			}()
			go func() {
				defer in.Close()
				for c := range queue {
					time.Sleep(time.Until(c.due))
					if _, err := in.Write(c.data); err != nil {
						for range queue {
						}
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		delay.Store(0)
		l.Close()
	})
	return l.Addr().String(), func(d time.Duration) { delay.Store(int64(d)) }
}
