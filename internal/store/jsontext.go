package store

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// Keep JSON in TEXT columns for logical backups and compatibility with
// existing rows. The prefix distinguishes compressed data from plain JSON.
const (
	CompressedJSONPrefix = "gzip:"
	repeatedJSONPrefix   = "zstd:"
	// repeatedJSONWindow is how far back a repeated part is found. gzip sees 32 KB.
	repeatedJSONWindow = 8 << 20
)

var errJSONTextTooLarge = errors.New("stored JSON exceeds its size limit")

// PackJSONText returns an empty string if the document cannot fit. Small
// documents stay plain so most reads need no decompressor.
func PackJSONText(raw []byte, storedLimit, decodedLimit int) string {
	if len(raw) > decodedLimit {
		return ""
	}
	if len(raw) <= min(8<<10, storedLimit) {
		return string(raw)
	}
	var buf bytes.Buffer
	w, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	_, _ = w.Write(raw)
	_ = w.Close()
	return packedJSONText(CompressedJSONPrefix, buf.Bytes(), raw, storedLimit)
}

func packedJSONText(prefix string, packed, raw []byte, storedLimit int) string {
	size := len(prefix) + base64.StdEncoding.EncodedLen(len(packed))
	if size <= storedLimit && size < len(raw) {
		return prefix + base64.StdEncoding.EncodeToString(packed)
	}
	if len(raw) <= storedLimit {
		return string(raw)
	}
	return ""
}

// PackRepeatedJSONText is PackJSONText for a document that holds the same long parts
// many times, far from each other, like the rows of a viewer with the same titles in
// them. It takes a fourth of the space, and a fourth of the reads on a slow disk. A
// release from before it cannot read the text, so it is for what can be made again.
func PackRepeatedJSONText(raw []byte, storedLimit, decodedLimit int) string {
	if len(raw) > decodedLimit || len(raw) <= min(8<<10, storedLimit) {
		return PackJSONText(raw, storedLimit, decodedLimit)
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(repeatedJSONWindow))
	if err != nil {
		return PackJSONText(raw, storedLimit, decodedLimit)
	}
	defer encoder.Close()
	return packedJSONText(repeatedJSONPrefix, encoder.EncodeAll(raw, nil), raw, storedLimit)
}

// UnpackJSONText also accepts the plain JSON written by older versions.
func UnpackJSONText(text string, decodedLimit int) ([]byte, error) {
	if payload, ok := strings.CutPrefix(text, repeatedJSONPrefix); ok {
		packed, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, err
		}
		decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(max(decodedLimit, repeatedJSONWindow))))
		if err != nil {
			return nil, err
		}
		defer decoder.Close()
		raw, err := decoder.DecodeAll(packed, nil)
		if errors.Is(err, zstd.ErrDecoderSizeExceeded) || err == nil && len(raw) > decodedLimit {
			return nil, errJSONTextTooLarge
		}
		return raw, err
	}
	payload, compressed := strings.CutPrefix(text, CompressedJSONPrefix)
	if !compressed {
		if len(text) > decodedLimit {
			return nil, errJSONTextTooLarge
		}
		return []byte(text), nil
	}
	reader, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, int64(decodedLimit)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > decodedLimit {
		return nil, errJSONTextTooLarge
	}
	return raw, nil
}
