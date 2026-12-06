package resolver

import (
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// maxFormatMemo bounds one scorer's memo; a full memo is cleared.
const maxFormatMemo = 20000

// formatMemo caches, per release, the indexes of the formats that matched.
// Safe for concurrent use; the zero value is ready.
type formatMemo struct {
	mu sync.RWMutex
	m  map[string][]int
}

func (c *formatMemo) get(key string) ([]int, bool) {
	c.mu.RLock()
	v, ok := c.m[key]
	c.mu.RUnlock()
	return v, ok
}

func (c *formatMemo) put(key string, idx []int) {
	c.mu.Lock()
	if c.m == nil || len(c.m) >= maxFormatMemo {
		c.m = make(map[string][]int, 1024)
	}
	c.m[key] = idx
	c.mu.Unlock()
}

// formatMemoKey names every input matchFormats reads: specMatch uses Name,
// Info.Group, Info.Edition, Info.Height, Info.Source, Size and Info.Languages;
// titleInput (Radarr) also reads Info.Title; the Original language rule reads
// original. Fields are length-prefixed so no two inputs share a key.
func formatMemoKey(r core.Release, original string) string {
	var b strings.Builder
	str := func(v string) {
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
	}
	str(r.Name)
	str(r.Info.Title)
	str(r.Info.Group)
	str(r.Info.Edition)
	str(string(r.Info.Source))
	str(original)
	b.WriteString(strconv.Itoa(r.Info.Height))
	b.WriteByte('/')
	b.WriteString(strconv.FormatInt(int64(r.Size), 10))
	b.WriteByte('/')
	b.WriteString(strconv.Itoa(len(r.Info.Languages)))
	for _, l := range r.Info.Languages {
		b.WriteByte(',')
		str(l)
	}
	return b.String()
}
