package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
)

type releaseMedia struct{ *bytes.Reader }

func (releaseMedia) Name() string      { return "disc.cue" }
func (releaseMedia) MIME() string      { return "application/octet-stream" }
func (releaseMedia) Close() error      { return nil }
func (releaseMedia) ReleaseID() string { return "r1" }

// http.fetchToCache saves one file of a source plugin's release: the bytes come
// from that plugin, the digests and the library are the caller's, and the
// caller needs sources permission instead of the source's network hosts.
func TestFetchToCacheStoresAPluginRelease(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	rec := installContent(t, env)
	setSources := func(level string) {
		t.Helper()
		rec.Manifest.Ether.Permissions.Sources = level
		var err error
		if rec.ManifestRaw, err = json.Marshal(rec.Manifest); err != nil {
			t.Fatal(err)
		}
		if err = env.m.store.upsert(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	setSources("search")

	const body = "123456789"
	var stored bytes.Buffer
	var asked []string
	var openErr error
	env.m.SetKindBackends(KindBackends{
		CachePut: func(_ context.Context, _, library, name string, r io.Reader) (string, error) {
			stored.Reset()
			_, err := io.Copy(&stored, r)
			return "blob:" + library + "/" + name, err
		},
		OpenRelease: func(_ context.Context, caller string, ref core.PluginReleaseRef, file string) (core.MediaSource, error) {
			asked = append(asked, caller+" "+ref.Plugin+" "+ref.ID+" "+file)
			return releaseMedia{bytes.NewReader([]byte(body))}, openErr
		},
	})
	h := env.m.HostFor(rec.ID)
	library := core.PluginLibraryKey(rec.ID, "recording")
	fetch := func(extra string) (FetchCacheResult, error) {
		raw := json.RawMessage(`[{"release":{"plugin":"community.example.engine","id":"r1"},"file":"disc.cue","libraryKey":"` + library + `","name":"disc.cue"` + extra + `}]`)
		out, err := CallDataHost(ctx, h, "http.fetchToCache", raw)
		if err != nil {
			return FetchCacheResult{}, err
		}
		var got FetchCacheResult
		return got, json.Unmarshal(out, &got)
	}

	// An owner who granted sources before releases could be copied is asked
	// first. Until Allow, nothing is opened.
	refused := func(answer string) {
		t.Helper()
		if _, err := fetch(""); !errors.Is(err, ErrPermissionDenied) || len(asked) != 0 {
			t.Fatalf("answer %q: err = %v, opened %q", answer, err, asked)
		}
		if g, err := env.m.GrantsOf(ctx, rec.ID); err != nil || g.CopyReleases != answer {
			t.Fatalf("answer = %q (%v), want %q", g.CopyReleases, err, answer)
		}
	}
	answer := func(value string) {
		t.Helper()
		g, err := env.m.GrantsOf(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		g.CopyReleases = value
		if err := env.m.SetGrants(ctx, rec.ID, g); err != nil {
			t.Fatal(err)
		}
		h = env.m.HostFor(rec.ID)
	}
	// Grants as they were saved before releases could be copied.
	if _, err := env.m.store.db.ExecContext(ctx, `UPDATE plugins_grants SET grants='{}' WHERE plugin=?`, rec.ID); err != nil {
		t.Fatal(err)
	}
	refused(CopyReleasesWanted)
	answer(CopyReleasesDeclined)
	refused(CopyReleasesDeclined)
	answer(CopyReleasesAllowed)
	// A client that leaves the answer out changes nothing.
	if err := env.m.SetGrants(ctx, rec.ID, Grants{}); err != nil {
		t.Fatal(err)
	}
	if g, err := env.m.GrantsOf(ctx, rec.ID); err != nil || g.CopyReleases != CopyReleasesAllowed {
		t.Fatalf("answer after a save without it = %q (%v)", g.CopyReleases, err)
	}

	got, err := fetch("")
	if err != nil {
		t.Fatal(err)
	}
	if got.Blob != "blob:"+library+"/disc.cue" || got.Size != 9 || got.CRC32 != "cbf43926" || got.SHA1 != "f7c3bc1d808e04732adf679965ccc34ca7ae3441" || stored.String() != body {
		t.Fatalf("result = %+v, stored %q", got, stored.String())
	}
	if want := rec.ID + " community.example.engine r1 disc.cue"; len(asked) != 1 || asked[0] != want {
		t.Fatalf("opened %q, want %q", asked, want)
	}

	for _, extra := range []string{`,"url":"https://data.example.test/x"`, `,"member":"a.bin"`, `,"resume":true`, `,"connections":4`} {
		if _, err := fetch(extra); err == nil {
			t.Errorf("a release was fetched with %s", extra)
		}
	}
	openErr = core.PreparingFromPending(1000)
	if _, err := fetch(""); !errors.Is(err, core.ErrPreparing) {
		t.Fatalf("while preparing: %v", err)
	}
	openErr = nil
	setSources("none")
	if _, err := fetch(""); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("without sources permission: %v", err)
	}
	if len(asked) != 2 {
		t.Fatalf("opened %d times, want 2", len(asked))
	}
}

// A package sent as raw bytes skips the permission review, so it brings no
// answer: the owner is asked like for any plugin installed earlier.
func TestARawUploadAllowsNoCopying(t *testing.T) {
	env := newTestEnv(t)
	const id = "org.example.raw-upload"
	req := httptest.NewRequest(http.MethodPost, "/install", bytes.NewReader(buildTestEtherPkg(t, id, "1.0.0", []string{"example.com"}, "search")))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	env.m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if g, err := env.m.GrantsOf(t.Context(), id); err != nil || g.CopyReleases != "" {
		t.Fatalf("answer after a raw upload = %q (%v)", g.CopyReleases, err)
	}
}

// shortMedia announces more bytes than it has.
type shortMedia struct {
	releaseMedia
	size int64
}

func (m shortMedia) Size() int64 { return m.size }

// A release file that ends early, or one the library has no room for, is an
// error and leaves nothing in the calling plugin's cache.
func TestFetchToCacheKeepsNoPartOfAPluginRelease(t *testing.T) {
	ctx := t.Context()
	env := newTestEnv(t)
	rec := installContent(t, env)
	rec.Manifest.Ether.Permissions.Sources = "search"
	var err error
	if rec.ManifestRaw, err = json.Marshal(rec.Manifest); err != nil {
		t.Fatal(err)
	}
	if err = env.m.store.upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err = env.m.SetGrants(ctx, rec.ID, Grants{CopyReleases: CopyReleasesAllowed}); err != nil {
		t.Fatal(err)
	}
	cache, err := blobcache.Open(t.TempDir(), blobcache.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	library := core.PluginLibraryKey(rec.ID, "recording")
	files := cache.Namespace(library, blobcache.Quota{})

	const body = "123456789"
	var limit int64
	media := core.MediaSource(releaseMedia{bytes.NewReader([]byte(body))})
	env.m.SetKindBackends(KindBackends{
		CacheLimit: func(string, string) int64 { return limit },
		CachePut: func(ctx context.Context, _, _, name string, r io.Reader) (string, error) {
			size := int64(-1)
			if known, ok := r.(interface{ ExpectedSize() int64 }); ok {
				size = known.ExpectedSize()
			}
			ref, err := files.Put(ctx, name, r, size)
			return string(ref), err
		},
		OpenRelease: func(context.Context, string, core.PluginReleaseRef, string) (core.MediaSource, error) {
			return media, nil
		},
	})
	h := env.m.HostFor(rec.ID)
	fetch := func() error {
		_, err := h.(*host).HTTPFetchToCache(ctx, FetchCacheRequest{
			Release: &core.PluginReleaseRef{Plugin: "community.example.engine", ID: "r1"}, File: "disc.cue",
			LibraryKey: library, Name: "disc.cue",
		})
		return err
	}
	empty := func(when string) {
		t.Helper()
		if held, blobs := files.Stats(); held != 0 || blobs != 0 {
			t.Fatalf("%s: %d bytes in %d blobs were kept", when, held, blobs)
		}
	}

	whole := media
	media = shortMedia{releaseMedia{bytes.NewReader([]byte(body))}, int64(len(body)) + 1}
	if err := fetch(); err == nil {
		t.Fatal("a file that ended early was saved")
	}
	empty("short read")

	media, limit = whole, int64(len(body))-1
	if err := fetch(); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("a full library: %v", err)
	}
	empty("full library")

	limit = int64(len(body))
	if err := fetch(); err != nil {
		t.Fatalf("a file that just fits: %v", err)
	}
	if held, blobs := files.Stats(); held != int64(len(body)) || blobs != 1 {
		t.Fatalf("saved %d bytes in %d blobs", held, blobs)
	}
}

// A new install shows the line about copying releases, so accepting it is the
// answer: the owner isn't asked a second time.
func TestAReviewedInstallAllowsCopyingReleases(t *testing.T) {
	ctx := t.Context()
	env := newTestEnv(t)
	man := contentManifest()
	man.Ether.Contributes.MediaKinds[0].Sync = KindSyncDecl{Mode: KindSyncPush}
	man.Ether.Permissions.Sources = "search"
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	p, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// library")}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.PermissionLines, ReleaseCopyPermissionLine) {
		t.Fatalf("review lines = %q", p.PermissionLines)
	}
	rec, err := env.m.Install(ctx, p, InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if g, err := env.m.GrantsOf(ctx, rec.ID); err != nil || g.CopyReleases != CopyReleasesAllowed {
		t.Fatalf("answer after install = %q (%v)", g.CopyReleases, err)
	}
}

// Whatever a host call fails with, the plugin reads no address beyond its host:
// a link can carry another plugin's signature or key.
func TestHostErrorsNameNoSignedAddress(t *testing.T) {
	err := mapHostError(fmt.Errorf(`Get "https://user:pw@cdn.example.test/d/TOKEN/f?sig=secret": %w`, core.ErrSourceUnavailable))
	text := err.Error()
	for _, secret := range []string{"user", "pw@", "TOKEN", "secret"} {
		if strings.Contains(text, secret) {
			t.Fatalf("error = %s", text)
		}
	}
	if !strings.Contains(text, "https://cdn.example.test/…") {
		t.Fatalf("error = %s", text)
	}
	if got := RedactAddresses("dial https://api.example.test: refused"); got != "dial https://api.example.test: refused" {
		t.Fatalf("a bare host changed: %s", got)
	}
	// An apostrophe is part of a file's name, not the end of the address.
	if got := RedactAddresses(`Get "https://cdn.example.test/O'Brien.mp4?sig=secret": reset`); got != `Get "https://cdn.example.test/…": reset` {
		t.Fatalf("error = %s", got)
	}
}
