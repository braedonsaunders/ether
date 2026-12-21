package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// keepDLRow is one Debrid-Link seedbox row as Keep reads it (Play's
// dlTorrent is unchanged), decoded one row at a time: a row that does not
// decode keeps no identity, and its siblings and the page are kept. Status
// and progress are kept as written and judged by keepDLState, so an odd
// value there leaves the row Unknown with its identity. Fields Keep does
// not use (the name, a file's progress) are not decoded.
type keepDLRow struct {
	ID              string          `json:"id"`
	HashString      string          `json:"hashString"`
	Status          json.RawMessage `json:"status"`
	DownloadPercent json.RawMessage `json:"downloadPercent"`
	SrvMaint        bool            `json:"srvMaint"`
	IsZip           bool            `json:"isZip"`
	Files           []keepDLFile    `json:"files"`
}

type keepDLFile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"downloadUrl"`
}

// keepDLRows decodes a Debrid-Link list answer row by row; false when the
// answer is not a list.
func keepDLRows(data []byte) ([]keepDLRow, bool) {
	var raw []json.RawMessage
	if json.Unmarshal(data, &raw) != nil || raw == nil {
		return nil, false
	}
	rows := make([]keepDLRow, len(raw))
	for i, r := range raw {
		if json.Unmarshal(r, &rows[i]) != nil {
			rows[i] = keepDLRow{} // no identity: the walk counts it unreadable
		}
	}
	return rows, true
}

// keepDLState is Debrid-Link's state rule. A server in maintenance, or a
// status that is negative or not an integer, is Unknown (no failure is
// invented). Keep then considers the item Finished with a
// status of 100 or more whatever the progress, or a progress of 100 or
// more. Otherwise a progress from 0 to under 100 is moving, and anything
// else (not a number, below 0, or under 100 but 100 once rounded) is
// Unknown. A missing or null status or progress reads as absent, as Play
// reads it (0).
func keepDLState(srvMaint bool, status, percent json.RawMessage) ObservedState {
	st := 0
	if !keepJSONAbsent(status) {
		n, err := strconv.Atoi(string(bytes.TrimSpace(status)))
		if err != nil {
			return ObservedUnknown
		}
		st = n
	}
	if srvMaint || st < 0 {
		return ObservedUnknown
	}
	pct, ok := keepDLPercent(percent)
	if st >= dlStatusFinished || pct >= 100 { // pct is 0 when not ok: the status alone decides
		return ObservedFinished
	}
	if !ok {
		return ObservedUnknown
	}
	return ObservedTransfer
}

// keepDLPercent reads a Debrid-Link progress exactly: 0 when
// absent, 100 when it is 100 or more, otherwise its whole part. ok is false
// (and the progress 0) for a value that is not a number, is below 0, or is
// under 100 but 100 once rounded.
func keepDLPercent(raw json.RawMessage) (int, bool) {
	if keepJSONAbsent(raw) {
		return 0, true
	}
	p, ok := keepNumber(raw)
	if !ok || p.Sign() < 0 {
		return 0, false
	}
	if p.Cmp(big.NewRat(100, 1)) >= 0 {
		return 100, true
	}
	if f, _ := p.Float64(); f >= 100 {
		return 0, false // under 100, but only rounding would tell
	}
	return int(new(big.Int).Quo(p.Num(), p.Denom()).Int64()), true
}

// keepNumber reads a JSON number exactly. A string, boolean or object is
// not one, and neither is a literal longer than 40 bytes or with an
// exponent beyond 20 either way: an odd number costs no more than a
// plain one.
func keepNumber(raw json.RawMessage) (*big.Rat, bool) {
	text := string(bytes.TrimSpace(raw))
	if text == "" || len(text) > 40 || text[0] != '-' && (text[0] < '0' || text[0] > '9') {
		return nil, false
	}
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		if exp, err := strconv.Atoi(text[i+1:]); err != nil || exp < -20 || exp > 20 {
			return nil, false
		}
	}
	return new(big.Rat).SetString(text)
}

// keepJSONAbsent reports a field that is missing or null.
func keepJSONAbsent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// keepTorrent is Debrid-Link's detail read for Keep: Play's torrent (the
// same request, errors and gone answer), decoded row by row as the listing
// is, so a row the listing can call finished is not lost to a progress
// written as 100.0 or a field Keep does not read.
func (p *debridLink) keepTorrent(ctx context.Context, id string) (*keepDLRow, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/seedbox/list", query: url.Values{"ids": {id}}})
	if err != nil {
		return nil, err
	}
	// Every row is read before one is taken: a row that cannot be read or
	// names no id may be the one asked for, and two rows for its id do not
	// agree on it.
	rows, listed := keepDLRows(data)
	unread := !listed
	var found *keepDLRow
	for i := range rows {
		switch rows[i].ID {
		case "":
			unread = true
		case id:
			unread = unread || found != nil
			found = &rows[i]
		}
	}
	switch {
	case unread:
		return nil, errors.New("debrid-link: unexpected torrent list")
	case found == nil:
		return nil, fmt.Errorf("debrid-link: torrent %s not listed: %w", id, ErrGone)
	}
	return found, nil
}

// keepMagnet reads magnet id for Keep: exactly one row, and that magnet's.
// Play's status takes the first row of any answer.
func (p *allDebrid) keepMagnet(ctx context.Context, id string, reply *apiReply) (*adListed, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status", query: url.Values{"id": {id}}, reply: reply})
	if err != nil {
		return nil, err
	}
	rows, err := decodeADMagnetList(data, true)
	if err != nil || len(rows) != 1 || rows[0].ID.String() != id {
		return nil, errKeepLookupAnswer
	}
	return &rows[0], nil
}

// keepMagnetFiles is magnetFiles (the same request and item check) for
// Keep: every file node, one without a link too (its id and link empty). A
// node it cannot read, or one nested past magnetFiles' depth, leaves the
// list incomplete.
func (p *allDebrid) keepMagnetFiles(ctx context.Context, id, expectedHash string) ([]File, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/magnet/files", form: url.Values{"id[]": {id}}})
	if err != nil {
		return nil, err
	}
	type node struct {
		N string            `json:"n"`
		S int64             `json:"s"`
		L string            `json:"l"`
		E []json.RawMessage `json:"e"`
	}
	var wrap struct {
		Magnets []struct {
			ID    json.Number       `json:"id"`
			Hash  json.RawMessage   `json:"hash"`
			Files []json.RawMessage `json:"files"`
		} `json:"magnets"`
	}
	if json.Unmarshal(data, &wrap) != nil || len(wrap.Magnets) != 1 {
		return nil, ErrListIncomplete
	}
	m := wrap.Magnets[0]
	var hash string
	if m.ID.String() != id || len(m.Hash) > 0 && (json.Unmarshal(m.Hash, &hash) != nil || !strings.EqualFold(hash, expectedHash)) {
		return nil, ErrListIncomplete
	}
	var out []File
	complete := true
	var walk func(prefix string, raws []json.RawMessage, depth int)
	walk = func(prefix string, raws []json.RawMessage, depth int) {
		if depth > 16 {
			complete = false
			return
		}
		for _, raw := range raws {
			var n node
			if json.Unmarshal(raw, &n) != nil {
				complete = false
				continue
			}
			name := path.Join(prefix, n.N)
			if len(n.E) > 0 {
				walk(name, n.E, depth+1)
				continue
			}
			out = append(out, File{ID: n.L, Path: name, Size: n.S, Link: n.L, selected: n.L != ""})
		}
	}
	walk("", m.Files, 0)
	if !complete {
		return nil, ErrListIncomplete
	}
	return out, nil
}

// keepStatus accepts flat and nested status responses for the requested Offcloud item.
func (p *offcloud) keepStatus(ctx context.Context, id string) (string, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/cloud/status"}, map[string]string{"requestId": id})
	if err != nil {
		return "", err
	}
	var wrap struct {
		Status    json.RawMessage
		RequestID *string `json:"requestId"`
	}
	if json.Unmarshal(data, &wrap) != nil || wrap.RequestID != nil && *wrap.RequestID != id {
		return "", errKeepLookupAnswer
	}
	var status string
	if json.Unmarshal(wrap.Status, &status) == nil && status != "" {
		return status, nil
	}
	var inner struct {
		Status    string
		RequestID *string `json:"requestId"`
	}
	if json.Unmarshal(wrap.Status, &inner) != nil || inner.Status == "" || inner.RequestID != nil && *inner.RequestID != id {
		return "", errKeepLookupAnswer
	}
	return inner.Status, nil
}

// keepCloudHash reads the info hash of an Offcloud history link as the walk
// checks it, as before: an http or https link is not Keep's (skip); a btih
// is taken as written (lowercase), except that a base32 one is read as its
// hex; failing that, a v2 btmh. A link of another scheme (not magnet, not
// none) is skipped too when its query has no xt parameter at all, read from
// the raw query, since the parser drops a parameter it cannot decode. A hash
// the walk cannot accept, or none, leaves the reading incomplete; a valid
// v2-only hash is skipped there.
func keepCloudHash(link string) (hash string, skip bool) {
	u, err := url.Parse(link)
	if err != nil {
		return "", false
	}
	if u.Scheme == "http" || u.Scheme == "https" {
		return "", true
	}
	named := false
	for _, part := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		k, _, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(k)
		named = named || err != nil || strings.EqualFold(key, "xt")
	}
	for _, xt := range u.Query()["xt"] {
		lower := strings.ToLower(xt)
		if v, ok := strings.CutPrefix(lower, "urn:btih:"); ok {
			if len(v) == 32 {
				return normalizeBareHash(v), false
			}
			return v, false
		}
		if v, ok := strings.CutPrefix(lower, "urn:btmh:1220"); ok && len(v) == 64 {
			hash = v
		}
	}
	return hash, !named && u.Scheme != "" && u.Scheme != "magnet"
}
