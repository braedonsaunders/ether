package localmedia

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/iso"
)

// Disc folder playback (spec item 7): a BDMV or VIDEO_TS folder is
// played as its main feature — the longest Blu-ray playlist's clips
// in order, or the largest DVD title set's VOBs in order — byte-
// concatenated at the stream layer, which is exact for MPEG-TS and
// MPEG-PS. Disc menus for folder sources are not offered: the disc
// session engine (internal/disc) takes ISO images and mounted
// sources; an .iso local file keeps that full path because it opens
// as an ordinary file and stream.ExpandDiscSource expands it
// downstream.

// DiscRootOf normalises a stored disc-folder path to the folder that
// holds BDMV/ or VIDEO_TS/. Stored relpaths name either that folder
// or the BDMV/VIDEO_TS child itself.
func DiscRootOf(abs string) string {
	base := strings.ToUpper(filepath.Base(abs))
	if base == "BDMV" || base == "VIDEO_TS" {
		return filepath.Dir(abs)
	}
	return abs
}

// IsDiscFolderPath reports whether abs is a disc root (or its
// BDMV/VIDEO_TS child) rather than a file.
func IsDiscFolderPath(abs string) bool {
	root := DiscRootOf(abs)
	for _, sub := range []string{"BDMV", "VIDEO_TS"} {
		if st, err := os.Stat(filepath.Join(root, sub)); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// DiscFeatureFiles returns the main feature's files of a disc folder
// in play order, plus a display name carrying a stream extension.
func DiscFeatureFiles(abs string) ([]string, string, error) {
	root := DiscRootOf(abs)
	if files, ok := blurayFeature(root); ok {
		return files, filepath.Base(root) + ".m2ts", nil
	}
	if files, ok := dvdFeature(root); ok {
		return files, filepath.Base(root) + ".vob", nil
	}
	return nil, "", core.ErrNotAvailable
}

func blurayFeature(root string) ([]string, bool) {
	playlistDir := filepath.Join(root, "BDMV", "PLAYLIST")
	streamDir := filepath.Join(root, "BDMV", "STREAM")
	entries, err := os.ReadDir(playlistDir)
	if err != nil {
		return largestStream(streamDir, ".m2ts")
	}
	var best *iso.MPLSPlayList
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mpls") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(playlistDir, e.Name())) //nolint:gosec // owner root
		if err != nil {
			continue
		}
		pl, err := iso.ParseMPLS(data)
		if err != nil || len(pl.PlayItems) == 0 {
			continue
		}
		if best == nil || pl.DurationTicks() > best.DurationTicks() {
			best = pl
		}
	}
	if best == nil {
		// No readable playlist: the largest stream is the usual
		// single-file feature rip.
		return largestStream(streamDir, ".m2ts")
	}
	var files []string
	for _, it := range best.PlayItems {
		p := filepath.Join(streamDir, it.ClipName+".m2ts")
		if _, err := os.Stat(p); err != nil {
			p = filepath.Join(streamDir, it.ClipName+".M2TS")
			if _, err := os.Stat(p); err != nil {
				return largestStream(streamDir, ".m2ts")
			}
		}
		files = append(files, p)
	}
	return files, len(files) > 0
}

func largestStream(dir, ext string) ([]string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var best string
	var bestSize int64
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ext) {
			continue
		}
		fi, err := e.Info()
		if err == nil && fi.Size() > bestSize {
			best, bestSize = filepath.Join(dir, e.Name()), fi.Size()
		}
	}
	if best == "" {
		return nil, false
	}
	return []string{best}, true
}

var vobTitleRE = regexp.MustCompile(`(?i)^VTS_(\d\d)_(\d)\.VOB$`)

func dvdFeature(root string) ([]string, bool) {
	dir := filepath.Join(root, "VIDEO_TS")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	type vob struct {
		path string
		part string
		size int64
	}
	sets := map[string][]vob{}
	sizes := map[string]int64{}
	for _, e := range entries {
		m := vobTitleRE.FindStringSubmatch(e.Name())
		if m == nil || m[2] == "0" { // _0 is the menu VOB
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		sets[m[1]] = append(sets[m[1]], vob{filepath.Join(dir, e.Name()), m[2], fi.Size()})
		sizes[m[1]] += fi.Size()
	}
	var bestSet string
	var bestSize int64
	for set, size := range sizes {
		if size > bestSize {
			bestSet, bestSize = set, size
		}
	}
	if bestSet == "" {
		return nil, false
	}
	vobs := sets[bestSet]
	sort.Slice(vobs, func(i, j int) bool { return vobs[i].part < vobs[j].part })
	files := make([]string, len(vobs))
	for i, v := range vobs {
		files[i] = v.path
	}
	return files, true
}
