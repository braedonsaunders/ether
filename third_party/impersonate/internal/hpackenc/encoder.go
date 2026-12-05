// Package hpackenc encodes header blocks with a given client's choices of
// indexing and Huffman coding, which show on the wire.
package hpackenc

import (
	"golang.org/x/net/http2/hpack"
)

// Policy is how one client's encoder writes fields.
type Policy struct {
	Huffman bool
	// Asked about a full table match; staticIndex is 0 for a dynamic one.
	Indexed     func(name, value string, staticIndex int) bool
	Incremental func(name string) bool
}

var DotNet = Policy{
	Indexed: func(name, _ string, static int) bool {
		return static > 0 && len(name) > 0 && name[0] == ':'
	},
	Incremental: func(string) bool { return false },
}

// Only matches static entries 2 to 7 in full.
var OkHttp = Policy{
	Huffman: true,
	Indexed: func(_, _ string, static int) bool {
		return static == 0 || (static >= 2 && static <= 7)
	},
	Incremental: notPseudoExceptAuthority,
}

var Chromium = Policy{
	Huffman:     true,
	Indexed:     func(string, string, int) bool { return true },
	Incremental: notPseudoExceptAuthority,
}

func notPseudoExceptAuthority(name string) bool {
	return name == ":authority" || len(name) == 0 || name[0] != ':'
}

type Encoder struct {
	policy  Policy
	table   dynamicTable
	maxSize uint32
	// Announced at the start of the next block.
	pendingSize *uint32
}

func NewEncoder(policy Policy) *Encoder {
	return &Encoder{policy: policy, table: dynamicTable{maxSize: 4096}, maxSize: 4096}
}

func (e *Encoder) SetMaxDynamicTableSize(size uint32) {
	if size > 4096 {
		size = 4096
	}
	if size == e.table.maxSize {
		return
	}
	e.table.setMaxSize(size)
	e.pendingSize = &size
}

func (e *Encoder) Encode(dst []byte, fields []hpack.HeaderField) []byte {
	if e.pendingSize != nil {
		dst = appendInt(dst, 5, 0x20, uint64(*e.pendingSize))
		e.pendingSize = nil
	}
	for _, f := range fields {
		if f.Sensitive {
			_, index := staticLookup(f.Name, f.Value)
			dst = appendInt(dst, 4, 0x10, uint64(index))
			if index == 0 {
				dst = e.appendString(dst, f.Name)
			}
			dst = e.appendString(dst, f.Value)
			continue
		}
		dst = e.encodeField(dst, f.Name, f.Value)
	}
	return dst
}

func (e *Encoder) encodeField(dst []byte, name, value string) []byte {
	staticFull, staticName := staticLookup(name, value)
	if staticFull > 0 && e.policy.Indexed(name, value, staticFull) {
		return appendInt(dst, 7, 0x80, uint64(staticFull))
	}
	dynFull, dynName := e.table.lookup(name, value)
	if dynFull > 0 && e.policy.Indexed(name, value, 0) {
		return appendInt(dst, 7, 0x80, uint64(len(staticTable)+dynFull))
	}
	nameIndex := staticName
	if nameIndex == 0 && dynName > 0 {
		nameIndex = len(staticTable) + dynName
	}
	if e.policy.Incremental(name) {
		dst = appendInt(dst, 6, 0x40, uint64(nameIndex))
		e.table.add(name, value)
	} else {
		dst = appendInt(dst, 4, 0x00, uint64(nameIndex))
	}
	if nameIndex == 0 {
		dst = e.appendString(dst, name)
	}
	return e.appendString(dst, value)
}

func (e *Encoder) appendString(dst []byte, s string) []byte {
	if e.policy.Huffman {
		if n := hpack.HuffmanEncodeLength(s); n < uint64(len(s)) {
			dst = appendInt(dst, 7, 0x80, n)
			return hpack.AppendHuffmanString(dst, s)
		}
	}
	dst = appendInt(dst, 7, 0x00, uint64(len(s)))
	return append(dst, s...)
}

// RFC 7541 5.1.
func appendInt(dst []byte, n uint8, flags byte, v uint64) []byte {
	max := uint64(1)<<n - 1
	if v < max {
		return append(dst, flags|byte(v))
	}
	dst = append(dst, flags|byte(max))
	v -= max
	for v >= 128 {
		dst = append(dst, byte(v&0x7f)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

type entry struct{ name, value string }

// Newest first, as HPACK numbers them.
type dynamicTable struct {
	entries []entry
	size    uint32
	maxSize uint32
}

func entrySize(name, value string) uint32 { return uint32(len(name) + len(value) + 32) }

func (t *dynamicTable) add(name, value string) {
	size := entrySize(name, value)
	if size > t.maxSize {
		t.entries, t.size = t.entries[:0], 0
		return
	}
	t.entries = append([]entry{{name, value}}, t.entries...)
	t.size += size
	t.evict()
}

func (t *dynamicTable) setMaxSize(size uint32) {
	t.maxSize = size
	t.evict()
}

func (t *dynamicTable) evict() {
	for t.size > t.maxSize && len(t.entries) > 0 {
		last := t.entries[len(t.entries)-1]
		t.size -= entrySize(last.name, last.value)
		t.entries = t.entries[:len(t.entries)-1]
	}
}

func (t *dynamicTable) lookup(name, value string) (full, nameOnly int) {
	for i, e := range t.entries {
		if e.name != name {
			continue
		}
		if e.value == value {
			return i + 1, i + 1
		}
		if nameOnly == 0 {
			nameOnly = i + 1
		}
	}
	return 0, nameOnly
}

func staticLookup(name, value string) (full, nameOnly int) {
	for i, e := range staticTable {
		if e.name != name {
			continue
		}
		if e.value == value {
			return i + 1, i + 1
		}
		if nameOnly == 0 {
			nameOnly = i + 1
		}
	}
	return 0, nameOnly
}

// RFC 7541 Appendix A.
var staticTable = [...]entry{
	{":authority", ""}, {":method", "GET"}, {":method", "POST"}, {":path", "/"},
	{":path", "/index.html"}, {":scheme", "http"}, {":scheme", "https"}, {":status", "200"},
	{":status", "204"}, {":status", "206"}, {":status", "304"}, {":status", "400"},
	{":status", "404"}, {":status", "500"}, {"accept-charset", ""}, {"accept-encoding", "gzip, deflate"},
	{"accept-language", ""}, {"accept-ranges", ""}, {"accept", ""}, {"access-control-allow-origin", ""},
	{"age", ""}, {"allow", ""}, {"authorization", ""}, {"cache-control", ""},
	{"content-disposition", ""}, {"content-encoding", ""}, {"content-language", ""}, {"content-length", ""},
	{"content-location", ""}, {"content-range", ""}, {"content-type", ""}, {"cookie", ""},
	{"date", ""}, {"etag", ""}, {"expect", ""}, {"expires", ""},
	{"from", ""}, {"host", ""}, {"if-match", ""}, {"if-modified-since", ""},
	{"if-none-match", ""}, {"if-range", ""}, {"if-unmodified-since", ""}, {"last-modified", ""},
	{"link", ""}, {"location", ""}, {"max-forwards", ""}, {"proxy-authenticate", ""},
	{"proxy-authorization", ""}, {"range", ""}, {"referer", ""}, {"refresh", ""},
	{"retry-after", ""}, {"server", ""}, {"set-cookie", ""}, {"strict-transport-security", ""},
	{"transfer-encoding", ""}, {"user-agent", ""}, {"vary", ""}, {"via", ""},
	{"www-authenticate", ""},
}
