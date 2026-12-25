package transcode

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// previewSource is one target's input for the keyframe copy.
type previewSource struct {
	slot int // of the target in its batch
	at   time.Duration
	url  string
	// clip marks a file of just the target's keyframe. It needs no seek and
	// costs the title's source nothing more.
	clip bool
}

// indexedPreviewSources reads each target's keyframe on its own through the
// container index. Targets without such a clip are left for a container seek.
// It fails when the source has gone meanwhile.
func (t *Thumbnails) indexedPreviewSources(ctx context.Context, src core.TrickplaySource, targets []time.Duration, inputs []string) (clips, seeks []previewSource, closeAll func(), err error) {
	var closers []func()
	closeAll = func() {
		for _, closeInput := range closers {
			closeInput()
		}
	}
	index := src.Info.KeyframesSource
	indexed := t.indexedPreviewInput != nil && (index == core.KeyframeIndexMKVCues || index == core.KeyframeIndexMP4SIDX)
	var start time.Duration
	if src.Info.FormatStartTime != nil {
		start = *src.Info.FormatStartTime
	}
	read := make(map[int]string) // by keyframe, empty when it has no clip
	for i, at := range targets {
		key := previewKeyframeIndex(src.Info.Keyframes, at+start)
		url, tried := read[key]
		if indexed && !tried {
			clip, closeInput, err := t.indexedPreviewInput(ctx, src.InputURL, at)
			if err == nil {
				closers = append(closers, closeInput)
				url = clip
			}
			if errors.Is(err, context.Canceled) || !previewSourceCurrent(ctx, src) {
				return nil, nil, closeAll, cmp.Or(ctx.Err(), context.Canceled)
			}
			read[key] = url
		}
		if url != "" {
			clips = append(clips, previewSource{slot: i, at: at, url: url, clip: true})
		} else {
			seeks = append(seeks, previewSource{slot: i, at: at, url: inputs[i]})
		}
	}
	return clips, seeks, closeAll, nil
}

// packetSheetFrame makes a sheet's cell from an MP4 sync sample, whose place
// and size the index tells. A nil frame leaves the cell to a container seek,
// which gets an input of its own.
func (t *Thumbnails) packetSheetFrame(ctx context.Context, src core.TrickplaySource, at time.Duration, filter string) []byte {
	if t.previewInput == nil || indexedPreviewVideo(src.Info) == nil {
		return nil
	}
	input, closeInput, err := t.previewInput(ctx, src.InputURL)
	if err != nil {
		return nil
	}
	defer closeInput()
	group, ok := indexedPreviewPackets(src.Info, []time.Duration{at}, []string{input})
	if !ok {
		return nil
	}
	dir, err := os.MkdirTemp("", "ether-preview-packet-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "packet.mkv")
	if _, err := group.write(ctx, path, group.packets, []string{input}); err != nil {
		t.log.Debug("indexed sheet packet fell back to a container seek", "err", err)
		return nil
	}
	return t.decodeSheetClip(ctx, path, filter)
}
