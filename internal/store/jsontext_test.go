package store

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// A document whose parts come again and again, a hundred kilobytes apart.
func repeatedDocument() []byte {
	var titles []string
	for i := range 400 {
		titles = append(titles, fmt.Sprintf(`{"key":%d,"title":"Title %d","summary":"%x"}`, i, i, bytes.Repeat([]byte{byte(i), byte(i * 7), byte(i * 31)}, 60)))
	}
	rows := make([]string, 20)
	for i := range rows {
		rows[i] = `{"items":[` + strings.Join(titles, ",") + `]}`
	}
	return []byte(`{"rows":[` + strings.Join(rows, ",") + `]}`)
}

func TestPackRepeatedJSONText(t *testing.T) {
	raw := repeatedDocument()
	const limit = 32 << 20
	packed, before := PackRepeatedJSONText(raw, limit, limit), PackJSONText(raw, limit, limit)
	if len(packed) == 0 || 4*len(packed) > len(before) {
		t.Fatalf("%d bytes take %d, and %d packed as other documents", len(raw), len(packed), len(before))
	}
	for name, text := range map[string]string{"packed": packed, "of an older release": before, "plain": string(raw)} {
		got, err := UnpackJSONText(text, limit)
		if err != nil || !bytes.Equal(got, raw) {
			t.Errorf("%s: %d bytes, %v", name, len(got), err)
		}
		if _, err := UnpackJSONText(text, len(raw)-1); !errors.Is(err, errJSONTextTooLarge) {
			t.Errorf("%s: a document above the limit: %v", name, err)
		}
	}
	if PackRepeatedJSONText(raw, limit, len(raw)-1) != "" || PackRepeatedJSONText(raw, 100, limit) != "" {
		t.Error("a document above a limit is stored")
	}
	if small := `{"rows":[]}`; PackRepeatedJSONText([]byte(small), limit, limit) != small {
		t.Error("a small document is packed")
	}
	for _, broken := range []string{packed[:len(packed)/2], repeatedJSONPrefix + "x", repeatedJSONPrefix} {
		if got, err := UnpackJSONText(broken, limit); err == nil && len(got) > 0 {
			t.Errorf("half a document gives %d bytes", len(got))
		}
	}
}
