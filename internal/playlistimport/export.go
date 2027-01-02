package playlistimport

import (
	"encoding/csv"
	"encoding/json"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// An empty playlist name routes a group to the viewer's favorites.
type Group struct {
	ID, Playlist string
	Tracks       []core.ImportTrack
}

// Export recognizes account downloads. Ordinary CSV and M3U keep their review flow.
func Export(format, name, text string) ([]Group, error) {
	text = strings.TrimPrefix(text, "\ufeff")
	switch strings.ToLower(format) {
	case "json":
		var data struct {
			Tracks    []struct{ Track, Artist, Album, URI, ISRC string }
			Albums    []struct{ Album, Artist string }
			Artists   []struct{ Name string }
			Playlists []struct {
				Name  string
				Items []struct {
					Track struct{ TrackName, ArtistName, AlbumName, TrackURI, ISRC string }
				}
			}
		}
		if json.Unmarshal([]byte(text), &data) != nil {
			return nil, ErrUnreadable
		}
		var groups []Group
		var library Group
		for _, t := range data.Tracks {
			library.Tracks = append(library.Tracks, song(t.Track, t.Artist, t.Album, t.URI, t.ISRC))
		}
		for _, a := range data.Albums {
			library.Tracks = append(library.Tracks, core.ImportTrack{Kind: "album", Title: a.Album, Artist: a.Artist})
		}
		for _, a := range data.Artists {
			library.Tracks = append(library.Tracks, core.ImportTrack{Kind: "artist", Title: a.Name, Artist: a.Name})
		}
		if len(library.Tracks) > 0 {
			groups = append(groups, library)
		}
		for _, p := range data.Playlists {
			g := Group{Playlist: strings.TrimSpace(p.Name)}
			if g.Playlist == "" {
				return nil, ErrUnreadable
			}
			for _, item := range p.Items {
				t := item.Track
				g.Tracks = append(g.Tracks, song(t.TrackName, t.ArtistName, t.AlbumName, t.TrackURI, t.ISRC))
			}
			if len(g.Tracks) > 0 {
				groups = append(groups, g)
			}
		}
		if len(groups) == 0 {
			return nil, ErrUnreadable
		}
		return groups, nil
	case "csv":
		r := csv.NewReader(strings.NewReader(text))
		r.FieldsPerRecord = -1
		header, err := r.Read()
		id := ""
		k := slices.Index(header, "Playlist ID")
		if k >= 0 {
			meta, e := r.Read()
			i := slices.Index(header, "Playlist Title")
			if e != nil || k >= len(meta) || i < 0 || i >= len(meta) || strings.TrimSpace(meta[i]) == "" {
				return nil, ErrUnreadable
			}
			name, id = meta[i], strings.TrimSpace(meta[k])
			header, err = r.Read()
		}
		if err != nil || !slices.Contains(header, "Video ID") {
			return nil, nil
		}
		if k < 0 {
			switch strings.ToLower(name) {
			case "liked music", "liked songs", "music-library-songs", "music library songs", "library songs":
				name = ""
			default:
				if strings.TrimSpace(name) == "" || (!slices.Contains(header, "Time Added") && !slices.Contains(header, "Playlist Video Creation Timestamp")) {
					return nil, nil
				}
			}
		}
		src, err := parseCSV(text[r.InputOffset():], header...)
		return []Group{{ID: id, Playlist: name, Tracks: src.Tracks}}, err
	}
	return nil, nil
}

func song(title, artist, album, id, isrc string) core.ImportTrack {
	if strings.TrimSpace(title) == "" {
		return core.ImportTrack{Kind: "missing", Title: id}
	}
	return core.ImportTrack{Kind: "track", Title: title, Artist: artist, Album: album, ISRC: isrc}
}
