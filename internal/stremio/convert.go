package stremio

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// Stream is one stream object an add-on answers (backend.go's stream, the
// one decoder of it). Installed add-ons and Ether source plugins
// (internal/plugins/adapters) convert their answers with the same code as
// the Stremio indexer.
type Stream = stream

// StreamAnswer is the response shared by stream and source search routes.
type StreamAnswer struct {
	Streams    []Stream        `json:"streams"`
	Incomplete json.RawMessage `json:"incomplete"`
}

// NotePartial records an explicit partial answer. Only literal true counts.
func (a StreamAnswer) NotePartial(ctx context.Context) bool {
	if string(a.Incomplete) != "true" {
		return false
	}
	core.NoteSourcePartial(ctx)
	core.NoteSearchIncomplete(ctx)
	return true
}

// PluginStreamMetadata is the optional ether block of a source stream.
type PluginStreamMetadata struct {
	ID          string   `json:"id,omitempty"`
	ReleaseName string   `json:"releaseName,omitempty"`
	Size        int64    `json:"size,omitempty"`
	Languages   []string `json:"languages,omitempty"`
	Lazy        bool     `json:"lazy,omitempty"`
	File        string   `json:"file,omitempty"`
	NZB         string   `json:"nzb,omitempty"`
	NZBXML      string   `json:"nzbXml,omitempty"`
	NZBRef      string   `json:"nzbRef,omitempty"`
	Password    string   `json:"password,omitempty"`
}

func (s stream) PluginMetadata() PluginStreamMetadata {
	var meta PluginStreamMetadata
	if len(s.Ether) > 0 {
		_ = json.Unmarshal(s.Ether, &meta)
	}
	return meta
}

// prepareStream normalizes the file index and applies trusted plugin hints
// while retaining a real video filename for identity checks.
func prepareStream(s stream, pluginMetadata bool) (stream, []string) {
	if s.FileIdx != nil && *s.FileIdx < 0 {
		s.FileIdx = nil
	}
	if !pluginMetadata {
		return s, nil
	}
	meta := s.PluginMetadata()
	if meta.ReleaseName != "" {
		hint := strings.TrimSpace(s.BehaviorHints.Filename)
		if nzb.IsVideoExt(hint[strings.LastIndexByte(hint, '.')+1:]) {
			s.ReleaseLabel = meta.ReleaseName
		} else {
			s.BehaviorHints.Filename = meta.ReleaseName
		}
		if s.Description == "" {
			s.Title = cmp.Or(s.Title, meta.ReleaseName)
		}
	}
	if meta.Size > 0 {
		s.BehaviorHints.VideoSize = meta.Size
	}
	return s, meta.Languages
}

// StreamHints is a stream's behaviorHints.
type StreamHints = behaviorHints

// ConvertOptions carry what Convert needs beyond the streams.
type ConvertOptions struct {
	// Origin is the add-on's own scheme://host[:port], the one private
	// address its stream URLs may reach.
	Origin string
	// Instance identifies the configured add-on in HTTP and NZB GUIDs.
	Instance string
	// DownloadsOnly accepts torrents and NZBs for category searches.
	DownloadsOnly bool
	// PluginMetadata enables the Ether stream block for source plugins.
	PluginMetadata bool
}

// Converted is the outcome of Convert. Source[i] is the index of the
// stream Releases[i] came from.
type Converted struct {
	Releases         []core.Release
	Source           []int
	SkippedNoHash    int
	SkippedAmbiguous int
	Dropped          Dropped
}

// Dropped counts the streams of an answer that were not used because of what
// they name.
type Dropped struct{ OtherTitle, OtherEpisode, Unnamed, NotASeasonPack int }

// Add counts o's streams too.
func (d *Dropped) Add(o Dropped) {
	d.OtherTitle += o.OtherTitle
	d.OtherEpisode += o.OtherEpisode
	d.Unnamed += o.Unnamed
	d.NotASeasonPack += o.NotASeasonPack
}

// Attrs are the counts as log attributes.
func (d Dropped) Attrs() []any {
	return []any{"otherTitle", d.OtherTitle, "otherEpisode", d.OtherEpisode, "unnamed", d.Unnamed, "notASeasonPack", d.NotASeasonPack}
}

// other counts a stream that names another title, or else another episode.
func (d *Dropped) other(title bool) {
	if title {
		d.OtherTitle++
	} else {
		d.OtherEpisode++
	}
}

// Convert turns an add-on's streams into releases exactly as the Stremio
// indexer does (convertWith).
func Convert(streams []Stream, req core.SearchRequest, look Lookup, opts ConvertOptions) Converted {
	var c Converted
	c.Releases, c.SkippedNoHash, c.SkippedAmbiguous = convertWith(streams, req, look.Packs, convertOptions{
		lookupID: look.ID, origin: opts.Origin, instance: opts.Instance, season: look.Season, entryEpisode: look.EntryEpisode, specialEpisode: look.SpecialEpisode, sources: &c.Source, dropped: &c.Dropped, downloadsOnly: opts.DownloadsOnly, pluginMetadata: opts.PluginMetadata,
	})
	return c
}

// MergeStreamLanguages appends explicitly declared languages without duplicates.
func MergeStreamLanguages(existing, extra []string) []string {
	if len(extra) == 0 {
		return existing
	}
	seen := make(map[string]bool, len(existing)+len(extra))
	var out []string
	for _, list := range [][]string{existing, extra} {
		for _, l := range list {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			key := strings.ToLower(l)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, l)
		}
	}
	return out
}
