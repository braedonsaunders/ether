package transcode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
)

const mkvVoid = 0xec

// stripMatroskaDolbyVision takes the Dolby Vision record out of the header of a run
// whose pictures go out without that layer. FFmpeg's muxer writes the record from the
// source, and only a filter that also reads every other unit of the film removes it.
func (r *run) stripMatroskaDolbyVision(path string) error {
	if r.headerStripped || !r.spec.matroskaHeaderFile() || !r.spec.Decision.VideoCopy || !r.spec.Decision.StripDolbyVision {
		return nil
	}
	r.headerStripped = true // once: the player reads the header only at the start
	header, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	found, err := voidDolbyVisionRecords(header)
	if err != nil {
		return err
	}
	if found {
		return writeFileAtomic(path, header)
	}
	return nil
}

// matroskaHeaderFile reports a run that writes its Matroska header to a file of its
// own, which Ether publishes.
func (s runSpec) matroskaHeaderFile() bool {
	return s.Decision.Container == ContainerMatroska && s.InitName != ""
}

// voidDolbyVisionRecords overwrites each Dolby Vision record in a Matroska header with
// an empty element of the same length, so that no offset in the header changes.
func voidDolbyVisionRecords(header []byte) (found bool, err error) {
	src, size := bytes.NewReader(header), int64(len(header))
	// each calls f for the elements in header[off:end].
	each := func(off, end int64, f func(id uint64, start, body, end int64) error) error {
		for off < end {
			id, body, n, err := ebmlElement(src, off, end)
			if err != nil {
				return err
			}
			next := body + n
			if n < 0 {
				next = end // the Segment, whose length is not known yet
			}
			if next > end {
				return errors.New("matroska: header ends inside an element")
			}
			if err := f(id, off, body, next); err != nil {
				return err
			}
			off = next
		}
		return nil
	}
	record := func(id uint64, start, body, end int64) error {
		if id != mkvAddMapping {
			return nil
		}
		nodes, ok := mkvNodes(header[body:end])
		if !ok {
			return errors.New("matroska: bad BlockAdditionMapping")
		}
		for _, n := range nodes {
			if n.id != mkvAddIDType {
				continue
			}
			switch mkvUint(n.body) {
			case 0x64766343, 0x64767643, 0x64767743, 0x68766345: // dvcC, dvvC, dvwC, hvcE
				length := end - start
				if length < 9 {
					return errors.New("matroska: bad Dolby Vision record")
				}
				clear(header[start:end])
				binary.BigEndian.PutUint64(header[start+1:], 1<<56|uint64(length-9))
				header[start] = mkvVoid
				found = true
				return nil
			}
		}
		return nil
	}
	tracks := func(id uint64, _, body, end int64) error {
		if id != mkvTracks {
			return nil
		}
		before := found
		found = false
		err := each(body, end, func(id uint64, _, body, end int64) error {
			if id != mkvTrackEntry {
				return nil
			}
			return each(body, end, record)
		})
		// The checksum comes first and covers what follows it.
		if err == nil && found && end-body >= 6 && header[body] == mkvCRC32 && header[body+1] == 0x84 {
			binary.LittleEndian.PutUint32(header[body+2:], crc32.ChecksumIEEE(header[body+6:end]))
		}
		found = found || before
		return err
	}
	err = each(0, size, func(id uint64, _, body, end int64) error {
		if id != mkvSegment {
			return nil
		}
		return each(body, end, tracks)
	})
	return found, err
}
