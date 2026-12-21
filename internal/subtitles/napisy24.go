package subtitles

// Napisy24 (napisy24.pl) subtitle provider, Polish only.
//
// Napisy24 has no published API. Subtitle clients (subliminal, Bazarr, the
// Kodi add-on, QNapi) use its agent endpoint:
//
//	POST https://napisy24.pl/run/CheckSubAgent.php
//	  postAction=CheckSub, ua=<user name>, ap=<password>,
//	  fh=<OpenSubtitles hash, 16 hex>, fs=<file size>, fn=<file name>, n24pref=1
//
// The answer is a status line, "|"-separated key:value facts about the video
// (fps, time, imdb, napisId, ftlumacz…), then "||" and a zip holding the
// subtitle. OK-2 carries a subtitle from the site's collection; OK-0, OK-1
// and OK-3 mean none; "login error" means the account was refused. The zip
// holds SubRip or MicroDVD, often in Windows-1250.
//
// The lookup needs the playing file's OpenSubtitles hash and size: local
// files are hashed during preparation, a stream by the automatic worker
// (two 64 KiB ranged reads, see automaticMovieHash) or when a viewer opens
// subtitle search. The agent takes agent (API) accounts, which Napisy24's
// admins grant by hand, not ordinary website logins, so Ether asks as the
// public client account, like the open-source clients. When
// Napisy24 does not know the file, or there is no hash, the title search in
// napisy24_title.go (no account) lists subtitles for other releases.

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const (
	napisy24BaseURL   = "https://napisy24.pl"
	napisy24AgentPath = "/run/CheckSubAgent.php"
)

// The public client account the open-source clients send to the agent:
// Bazarr ships it as its default ("Leave empty to use the defaults";
// custom_libs/subliminal_patch/providers/napisy24.py at f0190d54:
// "self.username = 'subliminal'; self.password = 'lanimilbus'"), as do
// subliminal's Napisy24 provider (Diaoul/subliminal PR #787:
// "def __init__(self, username='subliminal', password='lanimilbus')") and
// the napisy24 Stremio add-on. QNapi ships another pair (tantalosus).
// Napisy24 could withdraw it; the title search would still run.
const (
	napisy24PublicUser     = "subliminal"
	napisy24PublicPassword = "lanimilbus"
)

// errNapisy24Login is returned when Napisy24 refuses the account.
var errNapisy24Login = errors.New("napisy24 refused the public client account")

func (s *Service) napisy24Enabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.napisy24.Enabled && s.dir != ""
}

// UpdateNapisy24 swaps the Napisy24 settings (e.g. from config.Store.Subscribe).
func (s *Service) UpdateNapisy24(cfg config.Napisy24) {
	s.mu.Lock()
	s.napisy24 = cfg
	s.mu.Unlock()
}

type napisy24Answer struct {
	found  bool
	facts  map[string]string
	zipped []byte
}

func napisy24Request(ctx context.Context, base, agent, hash string, size int64, name string) (*http.Request, error) {
	form := url.Values{}
	form.Set("postAction", "CheckSub")
	form.Set("ua", napisy24PublicUser)
	form.Set("ap", napisy24PublicPassword)
	form.Set("fh", hash)
	form.Set("fs", strconv.FormatInt(size, 10))
	form.Set("fn", name)
	form.Set("n24pref", "1")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+napisy24AgentPath, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, logredact.TransportError(err, "napisy24", nil)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", agent)
	return req, nil
}

// readNapisy24 parses an agent answer. Bodies never go into errors: they may
// echo the request.
func readNapisy24(resp *http.Response) (napisy24Answer, error) {
	var a napisy24Answer
	if resp.StatusCode != http.StatusOK {
		return a, fmt.Errorf("napisy24: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil {
		return a, logredact.TransportError(err, "napisy24", nil)
	}
	if len(body) > maxSubtitleBytes {
		return a, fmt.Errorf("napisy24: answer too large")
	}
	head, rest, _ := bytes.Cut(body, []byte("||"))
	status := strings.TrimSpace(string(head))
	switch {
	case strings.HasPrefix(strings.ToLower(status), "login error"):
		return a, errNapisy24Login
	case !strings.HasPrefix(status, "OK-"):
		return a, fmt.Errorf("napisy24: unreadable answer")
	}
	a.facts = map[string]string{}
	for _, part := range strings.Split(status, "|")[1:] {
		if k, v, ok := strings.Cut(part, ":"); ok {
			a.facts[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	// Only OK-2 is a subtitle from Napisy24's own collection.
	if !strings.HasPrefix(status, "OK-2") {
		return a, nil
	}
	if len(rest) < 4 || rest[0] != 'P' || rest[1] != 'K' {
		return a, fmt.Errorf("napisy24: found a subtitle but sent no zip")
	}
	a.found, a.zipped = true, rest
	return a, nil
}

// napisy24SRT unzips the subtitle and returns it as UTF-8 SubRip.
func napisy24SRT(zipped []byte, fps float64) ([]byte, bool) {
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil {
		return nil, false
	}
	for _, f := range zr.File {
		switch strings.ToLower(filepath.Ext(f.Name)) {
		case ".srt", ".txt", ".sub":
		default:
			continue // Napisy24.pl.url and other extras
		}
		if f.FileInfo().IsDir() || f.UncompressedSize64 > maxSubtitleBytes {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, false
		}
		raw, err := io.ReadAll(io.LimitReader(r, maxSubtitleBytes+1))
		_ = r.Close()
		if err != nil || len(raw) > maxSubtitleBytes {
			return nil, false
		}
		srt, ok := legacySubtitleSRT(toUTF8Lang(raw, "pl"), fps)
		return []byte(srt), ok
	}
	return nil, false
}

func napisy24Key(hash string, size int64) string {
	return config.SubtitleProviderNapisy24 + ":" + hash + ":" + strconv.FormatInt(size, 10)
}

func parseNapisy24Key(key string) (string, int64, bool) {
	rest, ok := strings.CutPrefix(key, config.SubtitleProviderNapisy24+":")
	if !ok {
		return "", 0, false
	}
	hash, sz, ok := strings.Cut(rest, ":")
	size, err := strconv.ParseInt(sz, 10, 64)
	return hash, size, ok && err == nil && size > 0 && isHex(hash, 16)
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func napisy24FileName(releaseName string) string {
	name := filepath.Base(strings.TrimSpace(releaseName))
	if name == "" || name == "." || name == "/" {
		return "video.mkv"
	}
	return name
}

// askNapisy24 runs one agent lookup and returns the subtitle as SubRip, or
// nil when Napisy24 has none for this file.
func (s *Service) askNapisy24(ctx context.Context, hash string, size int64, name string) ([]byte, napisy24Answer, error) {
	s.mu.Lock()
	base := s.napisy24Base
	s.mu.Unlock()
	resp, err := s.send(ctx, func() (*http.Request, error) {
		return napisy24Request(ctx, base, s.agent, hash, size, name)
	})
	if err != nil {
		return nil, napisy24Answer{}, logredact.TransportError(err, "napisy24", nil)
	}
	defer resp.Body.Close()
	a, err := readNapisy24(resp)
	if err != nil || !a.found {
		return nil, a, err
	}
	fps, _ := strconv.ParseFloat(strings.ReplaceAll(a.facts["fps"], ",", "."), 64)
	if fps <= 0 {
		// A hash match is for this very file: its probed frame rate applies.
		fps = automaticFPS(ctx)
	}
	srt, ok := napisy24SRT(a.zipped, fps)
	if !ok {
		return nil, a, fmt.Errorf("napisy24: subtitle in a format Ether cannot read")
	}
	return srt, a, nil
}

func (s *Service) searchNapisy24(ctx context.Context, title *core.Title, lang, releaseName, hash string, size int64) ([]Candidate, error) {
	hash = strings.ToLower(hash)
	if title == nil || !matchesSearchLanguages(lang, "pl") {
		return nil, nil
	}
	if !isHex(hash, 16) || size <= 0 {
		return s.searchNapisy24Title(ctx, title)
	}
	key := napisy24Key(hash, size)
	if s.negativeHit(key) {
		return s.searchNapisy24Title(ctx, title)
	}
	srt, a, err := s.askNapisy24(ctx, hash, size, napisy24FileName(releaseName))
	if err != nil {
		// The title search needs no login: a refused account or a failed
		// hash lookup must not hide the subtitles it lists.
		s.log.Warn("napisy24 hash lookup failed", "err", err)
		if cands, terr := s.searchNapisy24Title(ctx, title); terr == nil && len(cands) > 0 {
			return cands, nil
		}
		return nil, err
	}
	if srt == nil {
		s.recordNegative(ctx, key)
		// Napisy24 does not know this file: list the title's subtitles
		// for other releases and let the picker judge them.
		return s.searchNapisy24Title(ctx, title)
	}
	s.keepProviderSubtitle(key, srt)
	fps, _ := strconv.ParseFloat(strings.ReplaceAll(a.facts["fps"], ",", "."), 64)
	return []Candidate{{
		FileID:   providerKeyFileID(key),
		FileName: napisy24FileName(releaseName),
		Language: "pl",
		// The hash matches the playing file, so the subtitle is for this release.
		Release:     releaseName,
		FPS:         canonicalFPS(fps),
		Uploader:    a.facts["ftlumacz"],
		HashMatch:   true,
		Provider:    "Napisy24",
		ProviderID:  config.SubtitleProviderNapisy24,
		providerKey: key,
	}}, nil
}

func (s *Service) downloadNapisy24(ctx context.Context, c Candidate) ([]byte, error) {
	if id, ok := napisy24ListingID(c.providerKey); ok {
		return s.downloadNapisy24Listing(ctx, c, id)
	}
	if srt := s.keptProviderSubtitle(c.providerKey); srt != nil {
		return srt, nil
	}
	hash, size, ok := parseNapisy24Key(c.providerKey)
	if !ok {
		return nil, fmt.Errorf("napisy24: candidate has no file hash")
	}
	srt, _, err := s.askNapisy24(ctx, hash, size, napisy24FileName(c.FileName))
	if err != nil {
		return nil, err
	}
	if srt == nil {
		return nil, core.ErrNotFound
	}
	s.keepProviderSubtitle(c.providerKey, srt)
	return srt, nil
}

// negativeHit reports a recent miss recorded by recordNegative.
func (s *Service) negativeHit(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.negative[key]
	if ok && !s.now().Before(until) {
		delete(s.negative, key)
		return false
	}
	return ok
}

// Napisy24 and NapiProjekt answer a lookup with the subtitle itself, and
// NapiProjekt refuses a repeat lookup of the same file soon after. The
// converted subtitle is kept briefly so a pick does not ask again.
const (
	providerKeepMax = 32
	providerKeepFor = time.Hour
	// providerKeepBytes caps the memory all kept subtitles may use, and
	// providerKeepItemMax a single one; a larger subtitle is not kept and a
	// pick asks again.
	providerKeepBytes   = 32 << 20
	providerKeepItemMax = 4 << 20
)

type keptSubtitle struct {
	srt []byte
	at  time.Time
}

func (s *Service) keepProviderSubtitle(key string, srt []byte) {
	if len(srt) > providerKeepItemMax {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.providerKept == nil {
		s.providerKept = map[string]keptSubtitle{}
	}
	now := s.now()
	delete(s.providerKept, key)
	total := 0
	for k, v := range s.providerKept {
		if now.Sub(v.at) > providerKeepFor {
			delete(s.providerKept, k)
			continue
		}
		total += len(v.srt)
	}
	for len(s.providerKept) > 0 && (len(s.providerKept) >= providerKeepMax || total+len(srt) > providerKeepBytes) {
		var oldest string
		for k, v := range s.providerKept {
			if oldest == "" || v.at.Before(s.providerKept[oldest].at) {
				oldest = k
			}
		}
		total -= len(s.providerKept[oldest].srt)
		delete(s.providerKept, oldest)
	}
	s.providerKept[key] = keptSubtitle{srt: srt, at: now}
}

func (s *Service) keptProviderSubtitle(key string) []byte {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.providerKept[key]
	if !ok || s.now().Sub(v.at) > providerKeepFor {
		return nil
	}
	return v.srt
}

// providerKeyFileID derives a stable positive id from a provider lookup key,
// like subdlFileID.
func providerKeyFileID(key string) int64 {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= 1099511628211
	}
	if h == 0 {
		return 1
	}
	return int64(h & 0x7fffffffffffffff)
}

// napisy24TestIMDB is The Matrix, which Napisy24 lists.
const napisy24TestIMDB = "tt0133093"

// TestNapisy24 checks that Napisy24 answers, with one title search.
func TestNapisy24(ctx context.Context) error {
	return testNapisy24(ctx, egress.Client(egress.CapMetadata, 10*time.Second), napisy24BaseURL)
}

func testNapisy24(ctx context.Context, hc *http.Client, base string) error {
	req, err := napisy24SearchRequest(ctx, base, "Ether v1", url.Values{"imdb": {napisy24TestIMDB}})
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return logredact.TransportError(err, "napisy24", nil)
	}
	defer resp.Body.Close()
	_, err = readNapisy24Listings(resp)
	return err
}
