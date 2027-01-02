package core

import "strings"

// WithoutLinks returns r without what reaches its source: download, stream
// and magnet links and request headers, which carry the indexer's or the
// service's credentials. What is left recognises the release when a search
// offers it again: its ID (made from the indexer and GUID), hashes, name and
// size. A GUID that is not a link stays.
func (r Release) WithoutLinks() Release {
	r.NZBURL, r.MagnetURL, r.StreamURL = "", "", ""
	r.StreamHeaders, r.AddonStream = nil, nil
	if linkLike(r.GUID) {
		r.GUID = ""
	}
	if linkLike(r.GUIDAttr) {
		r.GUIDAttr = ""
	}
	return r
}

// linkLike reports whether v is a URL or a magnet link rather than a plain
// identifier.
func linkLike(v string) bool {
	return strings.Contains(v, "://") || strings.Contains(v, "?") || strings.HasPrefix(strings.ToLower(v), "magnet:")
}
