package transcode

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	previewPacketLimit = 4 << 20 // playback serves a range up to this with one source read
	previewExactPacket = 2 << 20
	previewLargePacket = 512 << 10
)

var previewPacketClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type previewPacket struct {
	core.KeyframePoint
	slot int
}

// LacksPreviewSetup reports whether an MP4 could have pictures from its index,
// and only the decoder's setup is missing for them. It copies nothing.
func LacksPreviewSetup(info core.MediaInfo) bool {
	video := previewIndexVideo(info)
	if video == nil || video.PreviewDecoderConfig != "" {
		return false
	}
	// Other kinds of samples bring their setup in the pictures, or have none
	// that PreviewDecoderConfig takes.
	switch video.Codec {
	case "h264":
		return video.CodecTag == "" || video.CodecTag == "avc1"
	case "hevc":
		return video.CodecTag == "" || video.CodecTag == "hvc1"
	}
	return false
}

// MayPreviewFromIndex reports whether a title could have pictures from its
// index. For an MP4 the decoder's setup can still be missing. It copies nothing.
func MayPreviewFromIndex(info core.MediaInfo) bool {
	switch info.KeyframesSource {
	case core.KeyframeIndexMKVCues, core.KeyframeIndexMP4SIDX:
		return true
	case core.KeyframeIndexMP4STSS:
		return indexedPreviewVideo(info) != nil || LacksPreviewSetup(info)
	}
	return false
}

func indexedPreviewVideo(info core.MediaInfo) *core.StreamInfo {
	if video := previewIndexVideo(info); video != nil && video.PreviewDecoderConfig != "" {
		return video
	}
	return nil
}

// previewIndexVideo returns the video if its frames could be made from the
// index of an MP4. With several videos nobody knows whose the index is.
func previewIndexVideo(info core.MediaInfo) (video *core.StreamInfo) {
	for i := range info.Streams {
		if info.Streams[i].Type != "video" {
			continue
		}
		if video != nil {
			return nil
		}
		video = &info.Streams[i]
	}
	if info.KeyframesSource != core.KeyframeIndexMP4STSS || len(info.Keyframes) == 0 ||
		info.Keyframes[0].SampleSize == 0 || video == nil ||
		video.Rotation != nil && *video.Rotation != 0 ||
		video.SampleAspectRatio != "" && video.SampleAspectRatio != "1:1" ||
		video.Width <= 0 || video.Height <= 0 || video.Width > 4096 || video.Height > 2160 ||
		video.PixelFormat != "yuv420p" && video.PixelFormat != "yuv420p10le" {
		return nil
	}
	return video
}

// previewPackets are sync samples whose offsets and sizes the index tells,
// with what it takes to wrap them in a Matroska stream.
type previewPackets struct {
	video     *core.StreamInfo
	nalWidth  int
	track     []byte
	packets   []previewPacket
	groupSize int
}

func indexedPreviewPackets(info core.MediaInfo, targets []time.Duration, inputs []string) (previewPackets, bool) {
	video := indexedPreviewVideo(info)
	if video == nil {
		return previewPackets{}, false
	}
	config := []byte(video.PreviewDecoderConfig)
	nalWidth := nalLengthSize(config, 4)
	if video.Codec == "hevc" {
		nalWidth = nalLengthSize(config, 21)
	}
	if nalWidth == nil {
		return previewPackets{}, false
	}
	track := previewMatroskaTrack(video)
	if track == nil {
		return previewPackets{}, false
	}
	var start time.Duration
	if info.FormatStartTime != nil {
		start = *info.FormatStartTime
	}
	if start < -core.TrickplayMaxDuration || start > core.TrickplayMaxDuration {
		return previewPackets{}, false
	}
	packets := make([]previewPacket, 0, len(targets))
	groupSize := len(targets)
	for i, at := range targets {
		index := previewKeyframeIndex(info.Keyframes, at+start)
		if index < 0 {
			return previewPackets{}, false
		}
		p := info.Keyframes[index]
		if p.SampleSize == 0 || p.SampleSize > previewPacketLimit || p.Offset < 0 ||
			p.Offset > math.MaxInt64-int64(p.SampleSize) ||
			info.Size > 0 && p.Offset > info.Size-int64(p.SampleSize) || !isPreviewLoopback(inputs[i]) {
			return previewPackets{}, false
		}
		packets = append(packets, previewPacket{KeyframePoint: p, slot: i})
		if largePreviewVideo(video) && p.SampleSize > previewLargePacket {
			// Detailed UHD keyframes keep larger decoder surfaces resident.
			// Open at most two of them in one process, including hardware.
			groupSize = 2
		}
	}
	slices.SortStableFunc(packets, func(a, b previewPacket) int { return cmp.Compare(a.Time, b.Time) })
	return previewPackets{video: video, nalWidth: *nalWidth, track: track, packets: packets, groupSize: groupSize}, true
}

// write fetches packets and stores them as a file. It returns the slots that
// each of its pictures fills.
func (p previewPackets) write(ctx context.Context, path string, packets []previewPacket, inputs []string) ([][]int, error) {
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	slots, err := writePreviewPackets(ctx, file, p.video.Codec, p.nalWidth, p.track, packets, inputs)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return nil, errors.Join(err, closeErr)
	}
	return slots, nil
}

// Exact MP4 sync sample offsets and sizes already come from playback. Read
// just those packets and wrap them in a private video-only Matroska stream
// so one FFmpeg process can decode them without visiting the source headers.
func (t *Thumbnails) extractPreviewPackets(ctx context.Context, info core.MediaInfo, targets []time.Duration, inputs []string, dir string) ([][]byte, error) {
	group, ok := indexedPreviewPackets(info, targets, inputs)
	if !ok {
		return nil, nil
	}
	video, packets := group.video, group.packets
	filter, err := previewPictureFilter(t.width, video, filepath.Join(dir, "seek-preview-sdr.cube"))
	if err != nil {
		return nil, err
	}
	hardware := t.previewDecoder(video)
	frames := make([][]byte, len(targets))
	for first := 0; first < len(packets); {
		end := min(first+group.groupSize, len(packets))
		for end < len(packets) && packets[end].Offset == packets[end-1].Offset {
			end++ // Keep identical sample offsets in the same group.
		}
		part, err := t.decodeIndexedPackets(ctx, dir, group, packets[first:end], inputs, hardware, filter)
		if err != nil {
			return nil, err
		}
		for i, raw := range part {
			if raw != nil {
				frames[i] = raw
			}
		}
		first = end
	}
	return frames, nil
}

func (t *Thumbnails) decodeIndexedPackets(ctx context.Context, dir string, group previewPackets, packets []previewPacket, inputs []string, hardware previewDecoder, filter string) ([][]byte, error) {
	path := filepath.Join(dir, "packets.mkv")
	slotForPacket, err := group.write(ctx, path, packets, inputs)
	if err != nil {
		return nil, err
	}
	// The largest pictures keep the exact decode of a container seek.
	exact := slices.ContainsFunc(packets, func(p previewPacket) bool { return p.SampleSize > previewExactPacket })
	if exact {
		hardware.scale = ""
	}
	software := previewDecoder{}
	if group.video.Codec == "hevc" && t.width <= 320 && !exact {
		// These packets are independently decodable pictures. There are
		// no inter-frame references to preserve, and at preview width the
		// downsampling already smooths HEVC block boundaries.
		software.input = []string{"-skip_loop_filter", "all"}
	}
	decoder := hardware
	if len(hardware.input) == 0 {
		decoder = software
	}
	input := []string{"-protocol_whitelist", "file", "-f", "matroska", "-i", path}
	jpegs, err := t.decodePreviewTimeline(ctx, dir, "packets", len(slotForPacket), decoder, filter, input)
	if err != nil && decoder.scale != "" && ctx.Err() == nil {
		decoder.scale = ""
		jpegs, err = t.decodePreviewTimeline(ctx, dir, "packets", len(slotForPacket), decoder, filter, input)
	}
	if err != nil && len(hardware.input) != 0 && ctx.Err() == nil {
		jpegs, err = t.decodePreviewTimeline(ctx, dir, "packets", len(slotForPacket), software, filter, input)
	}
	if err != nil {
		return nil, err
	}
	frames := make([][]byte, len(inputs))
	for i, slots := range slotForPacket {
		for _, slot := range slots {
			frames[slot] = jpegs[i]
		}
	}
	return frames, nil
}

func isPreviewLoopback(input string) bool {
	u, err := url.Parse(input)
	if err != nil || u.Scheme != "http" || u.User != nil {
		return false
	}
	return u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
}

func writePreviewPackets(ctx context.Context, w io.Writer, codec string, nalWidth int, track []byte, packets []previewPacket, inputs []string) ([][]int, error) {
	if _, err := w.Write(track); err != nil {
		return nil, err
	}
	var maxSample uint32
	for _, p := range packets {
		maxSample = max(maxSample, p.SampleSize)
	}
	buffer := make([]byte, maxSample)
	var slots [][]int
	var previous int64 = -1
	for _, p := range packets {
		if p.Offset == previous {
			slots[len(slots)-1] = append(slots[len(slots)-1], p.slot)
			continue
		}
		sample := buffer[:p.SampleSize]
		if err := readPreviewPacket(ctx, inputs[p.slot], p.Offset, sample); err != nil {
			return nil, err
		}
		if !previewRandomAccessPacket(sample, codec, nalWidth) {
			return nil, errors.New("sync sample has no independent picture")
		}
		// The synthetic PTS identifies the output JPEG. Separate clusters
		// avoid a signed block timecode limit on larger request windows.
		if err := writePreviewBlock(w, uint32(len(slots)*1000), sample); err != nil {
			return nil, err
		}
		previous = p.Offset
		slots = append(slots, []int{p.slot})
	}
	return slots, nil
}

// readPreviewPacket asks for the whole packet at once. Every range is a
// request to the title's source, and a debrid service answers each of them
// only after a second or more.
func readPreviewPacket(ctx context.Context, input string, offset int64, packet []byte) error {
	end := offset + int64(len(packet)) - 1
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, input, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
	resp, err := previewPacketClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var first, last, total int64
	scanned, _ := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &first, &last, &total)
	if resp.StatusCode != http.StatusPartialContent || scanned != 3 || first != offset || last != end || total <= end {
		return fmt.Errorf("invalid seek preview range response: %d", resp.StatusCode)
	}
	_, err = io.ReadFull(resp.Body, packet)
	return err
}

func writePreviewBlock(w io.Writer, pts uint32, sample []byte) error {
	// Timestamp and SimpleBlock each have a one-byte ID, four-byte
	// size and four-byte body prefix. Append the compressed frame
	// separately so it never gets copied to build EBML headers.
	const fields = 2 * (1 + 4 + 4)
	var header [8 + fields]byte
	out := binary.BigEndian.AppendUint32(header[:0], 0x1F43B675)
	out = binary.BigEndian.AppendUint32(out, uint32(fields+len(sample))|0x10000000)
	out = append(out, 0xE7)
	out = binary.BigEndian.AppendUint32(out, 0x10000004)
	out = binary.BigEndian.AppendUint32(out, pts)
	out = append(out, 0xA3)
	out = binary.BigEndian.AppendUint32(out, uint32(4+len(sample))|0x10000000)
	out = append(out, 0x81, 0, 0, 0x80)
	if _, err := w.Write(out); err != nil {
		return err
	}
	_, err := w.Write(sample)
	return err
}

func previewRandomAccessPacket(sample []byte, codec string, width int) bool {
	for len(sample) > width {
		var n int
		for _, b := range sample[:width] {
			n = n<<8 | int(b)
		}
		sample = sample[width:]
		if n < 1 || n > len(sample) {
			return false
		}
		nal := sample[0]
		if codec == "h264" {
			typ := nal & 31
			if typ >= 1 && typ <= 5 {
				return typ == 5
			}
		} else {
			typ := (nal >> 1) & 63
			if typ <= 31 {
				return n >= 2 && typ >= 16 && typ <= 21
			}
		}
		sample = sample[n:]
	}
	return false
}

func previewMatroskaTrack(video *core.StreamInfo) []byte {
	var codec string
	switch video.Codec {
	case "h264":
		codec = "V_MPEG4/ISO/AVC"
	case "hevc":
		codec = "V_MPEGH/ISO/HEVC"
	default:
		return nil
	}
	header := previewElement(0x1A45DFA3,
		previewElement(0x4286, []byte{1}), previewElement(0x42F7, []byte{1}),
		previewElement(0x42F2, []byte{4}), previewElement(0x42F3, []byte{8}),
		previewElement(0x4282, []byte("matroska")), previewElement(0x4287, []byte{4}), previewElement(0x4285, []byte{2}))
	info := previewElement(0x1549A966, previewElement(0x2AD7B1, []byte{0x0F, 0x42, 0x40}),
		previewElement(0x4D80, []byte("Ether")), previewElement(0x5741, []byte("Ether")))
	geometry := previewElement(0xE0,
		previewElement(0xB0, binary.BigEndian.AppendUint16(nil, uint16(video.Width))),
		previewElement(0xBA, binary.BigEndian.AppendUint16(nil, uint16(video.Height))),
		previewMatroskaColour(video))
	track := previewElement(0x1654AE6B, previewElement(0xAE,
		previewElement(0xD7, []byte{1}), previewElement(0x73C5, []byte{1}), previewElement(0x83, []byte{1}),
		previewElement(0x86, []byte(codec)), previewElement(0x63A2, []byte(video.PreviewDecoderConfig)), geometry))
	return bytes.Join([][]byte{header, {0x18, 0x53, 0x80, 0x67, 0xFF}, info, track}, nil)
}

func previewMatroskaColour(video *core.StreamInfo) []byte {
	var colour []byte
	fields := []struct {
		id     uint32
		value  string
		values map[string]byte
	}{
		{0x55B1, video.ColorSpace, map[string]byte{"bt709": 1, "bt470bg": 5, "smpte170m": 6, "bt2020nc": 9, "bt2020c": 10}},
		{0x55B9, video.ColorRange, map[string]byte{"tv": 1, "pc": 2}},
		{0x55BA, video.ColorTransfer, map[string]byte{"bt709": 1, "smpte170m": 6, "iec61966-2-1": 13, "smpte2084": 16, "arib-std-b67": 18}},
		{0x55BB, video.ColorPrimaries, map[string]byte{"bt709": 1, "bt470bg": 5, "smpte170m": 6, "bt2020": 9, "smpte432": 12}},
	}
	for _, field := range fields {
		if value := field.values[field.value]; value != 0 {
			colour = append(colour, previewElement(field.id, []byte{value})...)
		}
	}
	if len(colour) == 0 {
		return nil
	}
	return previewElement(0x55B0, colour)
}

// All elements here are bounded by the packet limit, so a four-byte EBML
// size is sufficient. Use the shortest representation for the element ID.
func previewElement(id uint32, parts ...[]byte) []byte {
	size := 0
	for _, part := range parts {
		size += len(part)
	}
	header := binary.BigEndian.AppendUint32(nil, id)
	header = bytes.TrimLeft(header, "\x00")
	out := slices.Grow(header, 4+size)
	out = binary.BigEndian.AppendUint32(out, uint32(size)|0x10000000)
	for _, part := range parts {
		out = append(out, part...)
	}
	return out
}
