package livetv

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type memoryRelaySegment struct {
	core.HLSSession
	data []byte
}

func (m memoryRelaySegment) ServeSegment(w http.ResponseWriter, r *http.Request, _ int) {
	w.Header().Set("Content-Type", "video/mp2t")
	http.ServeContent(w, r, "0.ts", time.Time{}, bytes.NewReader(m.data))
}

func TestLocalRelaySegmentCapacity(t *testing.T) {
	for _, size := range []int{3600000, (2 << 20) + 188} {
		data := bytes.Repeat([]byte{0x47}, size)
		origin := localRelayOrigin{hls: memoryRelaySegment{data: data}}
		got, err := origin.get(t.Context(), "0.ts", 0, 0)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("bad relay segment, error %v", err)
		}
		t.Logf("bytes %d, capacity %d", len(got), cap(got))
		if cap(got) > len(got) {
			t.Error("retained recorder slack")
		}
	}
}
