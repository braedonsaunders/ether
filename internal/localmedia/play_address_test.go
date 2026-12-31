package localmedia

import (
	"bytes"
	"io"

	"github.com/braedonsaunders/ether/internal/webfolder"
)

func rangeOf(part []byte, size int64) webfolder.Range {
	return webfolder.Range{Body: io.NopCloser(bytes.NewReader(part)), Length: int64(len(part)), Size: size}
}
