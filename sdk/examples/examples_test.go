package examples_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/kit"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

type fixtureHost struct {
	plugins.Host
	kv                   map[string][]byte
	folders              map[string][]plugins.FolderEntry
	channel, guide, boot []byte
	settings             map[string]any
}

func (h *fixtureHost) Settings(_ context.Context) (map[string]any, error) {
	if h.settings != nil {
		return h.settings, nil
	}
	return map[string]any{}, nil
}
func (h *fixtureHost) KVGet(_ context.Context, k string) ([]byte, bool, error) {
	v, ok := h.kv[k]
	return v, ok, nil
}
func (h *fixtureHost) KVPut(_ context.Context, k string, v []byte) error { h.kv[k] = v; return nil }
func (h *fixtureHost) KVDelete(_ context.Context, k string) error        { delete(h.kv, k); return nil }
func (h *fixtureHost) KVList(_ context.Context, p string) ([]string, error) {
	var out []string
	for k := range h.kv {
		if strings.HasPrefix(k, p) {
			out = append(out, k)
		}
	}
	return out, nil
}
func (h *fixtureHost) KVUsage(context.Context) (plugins.KVUsage, error) {
	var used int64
	for _, v := range h.kv {
		used += int64(len(v))
	}
	keys := int64(len(h.kv))
	return plugins.KVUsage{Bytes: used + keys*plugins.KVKeyChargeBytes, Keys: keys, QuotaBytes: plugins.KVQuotaBytes, QuotaKeys: plugins.KVQuotaKeys}, nil
}
func (h *fixtureHost) FoldersRoots(context.Context) ([]string, error) {
	return []string{"/media", "/shows"}, nil
}
func (h *fixtureHost) FoldersList(_ context.Context, root, path string, options ...plugins.FolderListOptions) (plugins.FolderPage, error) {
	if path != "" {
		root += "/" + path
	}
	return plugins.FolderPage{Entries: append([]plugins.FolderEntry{}, h.folders[root]...)}, nil
}
func (h *fixtureHost) MatchFolderNFO(_ context.Context, root, path, kind string, _ int64) (*plugins.LocalNFOMatch, error) {
	if root == "/media" && path == "Unmatched/movie.nfo" && kind == "movie" {
		return &plugins.LocalNFOMatch{TMDBID: 30, Type: "movie"}, nil
	}
	return nil, nil
}

func (h *fixtureHost) FoldersStat(_ context.Context, root, path string) (plugins.FolderEntry, error) {
	return plugins.FolderEntry{Path: path}, nil
}
func (h *fixtureHost) CatalogSearch(_ context.Context, q string, _, _ int) (json.RawMessage, error) {
	if q == "Example Movie" {
		return json.RawMessage(`{"titles":[{"id":1,"tmdbId":10,"title":"Example Movie","type":"movie","year":2001}]}`), nil
	}
	if q == "Example Show" {
		return json.RawMessage(`{"titles":[{"id":2,"tmdbId":20,"title":"Example Show","type":"show"}]}`), nil
	}
	return json.RawMessage(`{"titles":[]}`), nil
}
func (h *fixtureHost) HTTPFetch(_ context.Context, r plugins.FetchRequest) (plugins.FetchResponse, error) {
	v := h.guide
	if strings.Contains(r.URL, "boot.pluto.tv") {
		v = h.boot
	}
	if strings.Contains(r.URL, "channels.json") {
		v = h.channel
	}
	return plugins.FetchResponse{Status: 200, Body: v}, nil
}
func (h *fixtureHost) Log(context.Context, string, string, map[string]any) error { return nil }
func fixture(t *testing.T, p string) []byte {
	t.Helper()
	b, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func TestExamplesPackAndRunHosted(t *testing.T) {
	for _, name := range []string{"pluto-tv"} {
		t.Run(name, func(t *testing.T) {
			pkg, err := kit.LoadDir(name)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := kit.Pack(pkg)
			if err != nil {
				t.Fatal(err)
			}
			packed, err := kit.LoadPkgBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			if packed.Manifest.Ether.Runtime.Entry != "dist/plugin.js" {
				t.Fatal("SDK entry was not bundled")
			}
			h := &fixtureHost{kv: map[string][]byte{}}
			h.channel = fixture(t, "pluto-tv/tests/fixtures/channels.json")
			h.guide = fixture(t, "pluto-tv/tests/fixtures/guide.json")
			h.boot = fixture(t, "pluto-tv/tests/fixtures/boot.json")
			engine := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
			defer engine.Close()
			rt, err := plugins.HostedRuntimeFactory(engine)(plugins.Installed{ID: packed.Manifest.ID, Manifest: packed.Manifest, Host: h, Files: func(p string) ([]byte, bool) { v, ok := packed.Files[p]; return v, ok }})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			call := func(method, path, body string) plugins.Response {
				t.Helper()
				r, e := rt.Call(context.Background(), plugins.Request{Method: method, Path: path, Body: json.RawMessage(body)})
				if e != nil || r.Status != 200 {
					t.Fatalf("%s: %d %s %v", path, r.Status, r.Body, e)
				}
				return r
			}
			{

				r := call("GET", "/ether/channels.json", "")
				if !strings.Contains(string(r.Body), "Bloomberg TV+") {
					t.Fatalf("channels: %s", r.Body)
				}
				r = call("GET", "/ether/guide/62b976b93279cb000772c6f9.json", "")
				if !strings.Contains(string(r.Body), "Bloomberg TV+") {
					t.Fatalf("guide: %s", r.Body)
				}
				r = call("GET", "/stream/tv/62b976b93279cb000772c6f9.json", "")
				if !strings.Contains(string(r.Body), "fixture-token") {
					t.Fatalf("stream: %s", r.Body)
				}
			}
		})
	}
}

func TestStudioExamplesPackAndConform(t *testing.T) {
	for _, name := range []string{"tvmaze", "october-after-dark", "canada-live", "easydebrid", "travel-mode", "movie-night", "english-dubs", "smart-lights", "sports", "news-desk"} {
		t.Run(name, func(t *testing.T) {
			pkg, err := kit.LoadDir(name)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := kit.Pack(pkg)
			if err != nil {
				t.Fatal(err)
			}
			packed, err := kit.LoadPkgBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			report := kit.Check(context.Background(), packed)
			if !report.OK {
				t.Fatalf("install conformance: %+v", report.Errors)
			}
		})
	}
}

func (fixtureHost) FoldersHash(context.Context, string, string, ...plugins.FolderHashOptions) (plugins.FolderHash, error) {
	return plugins.FolderHash{}, nil
}

func (fixtureHost) FoldersHashStart(context.Context, string, string, ...plugins.FolderHashOptions) (plugins.FolderHashJob, error) {
	return plugins.FolderHashJob{}, nil
}

func (fixtureHost) FoldersFrame(context.Context, string, string, plugins.FolderFrameOptions) (plugins.FolderFrame, error) {
	return plugins.FolderFrame{}, fmt.Errorf("folders.frame requires the hosted runtime")
}

func (fixtureHost) FoldersHashPoll(context.Context, string) (plugins.FolderHashJob, error) {
	return plugins.FolderHashJob{}, nil
}

func (fixtureHost) FoldersHashCancel(context.Context, string) (plugins.FolderHashJob, error) {
	return plugins.FolderHashJob{}, nil
}

// The news desk answers its screen's sources and action inside the real
// hosted runtime: images as package assets, follows kept per viewer.
func TestNewsDeskScreenRoutes(t *testing.T) {
	pkg, err := kit.LoadDir("news-desk")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kit.Pack(pkg)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := kit.LoadPkgBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	h := &fixtureHost{kv: map[string][]byte{}}
	engine := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer engine.Close()
	rt, err := plugins.HostedRuntimeFactory(engine)(plugins.Installed{ID: packed.Manifest.ID, Manifest: packed.Manifest, Host: h, Files: func(p string) ([]byte, bool) { v, ok := packed.Files[p]; return v, ok }})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	call := func(path, body string) string {
		t.Helper()
		r, e := rt.Call(context.Background(), plugins.Request{Method: "POST", Path: path, Body: json.RawMessage(body), Headers: map[string]string{"X-Ether-Viewer": "7"}})
		if e != nil || r.Status != 200 {
			t.Fatalf("%s: %d %s %v", path, r.Status, r.Body, e)
		}
		return string(r.Body)
	}
	front := call("/ether/v1/screens/desk/sources/front", `{"args":{"topic":"tech"},"page":"index","locale":"en","tz":"UTC"}`)
	if !strings.Contains(front, `"$image":"asset:assets/story.svg"`) || !strings.Contains(front, "Technology") {
		t.Fatalf("front = %s", front)
	}
	act := call("/ether/v1/screens/desk/actions/follow-topic", `{"args":{"topic":"tech","on":true},"page":"index","params":{"topic":"tech"},"locale":"en","tz":"UTC"}`)
	if !strings.Contains(act, `"followsTopic":true`) {
		t.Fatalf("action = %s", act)
	}
	mine := call("/ether/v1/screens/desk/sources/following", `{"args":{"topic":"tech"},"page":"index","locale":"en","tz":"UTC"}`)
	if !strings.Contains(mine, `"followsTopic":true`) {
		t.Fatalf("following = %s", mine)
	}
}

// oidcHost plays the OpenID Connect provider: discovery, keys and a token
// endpoint that issues an ID token for the nonce the plugin sent.
type oidcHost struct {
	fixtureHost
	key   *rsa.PrivateKey
	nonce string
}

func (h *oidcHost) idToken() string {
	b64 := base64.RawURLEncoding.EncodeToString
	head := b64([]byte(`{"alg":"RS256","kid":"k1"}`))
	now := time.Now().Unix()
	body, _ := json.Marshal(map[string]any{"iss": "https://auth.example.com", "aud": "ether", "sub": "user-1",
		"iat": now, "exp": now + 300, "nonce": h.nonce, "preferred_username": "carol", "groups": []string{"ether"}})
	digest := sha256.Sum256([]byte(head + "." + b64(body)))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, h.key, crypto.SHA256, digest[:])
	return head + "." + b64(body) + "." + b64(sig)
}

func (h *oidcHost) Settings(context.Context) (map[string]any, error) {
	return map[string]any{"issuer": "https://auth.example.com", "clientId": "ether"}, nil
}
func (h *oidcHost) SecretGet(context.Context, string) (string, error) { return "", nil }
func (h *oidcHost) HTTPFetch(_ context.Context, r plugins.FetchRequest) (plugins.FetchResponse, error) {
	switch r.URL {
	case "https://auth.example.com/jwks":
		b64 := base64.RawURLEncoding.EncodeToString
		e := big.NewInt(int64(h.key.E)).Bytes()
		return plugins.FetchResponse{Status: 200, Body: []byte(`{"keys":[{"kty":"RSA","kid":"k1","n":"` + b64(h.key.N.Bytes()) + `","e":"` + b64(e) + `"}]}`)}, nil
	case "https://auth.example.com/token":
		return plugins.FetchResponse{Status: 200, Body: []byte(`{"id_token":"` + h.idToken() + `","access_token":"at"}`)}, nil
	case "https://auth.example.com/.well-known/openid-configuration":
	default:
		return plugins.FetchResponse{Status: 404}, nil
	}
	return plugins.FetchResponse{Status: 200, Body: []byte(`{"issuer":"https://auth.example.com",
		"authorization_endpoint":"https://auth.example.com/authorize","token_endpoint":"https://auth.example.com/token",
		"jwks_uri":"https://auth.example.com/jwks","code_challenge_methods_supported":["S256"]}`)}, nil
}

// The OpenID Connect sign-in plugin packs and starts a sign-in in the hosted
// runtime; its protocol checks are covered by oidc/tests.
func TestOIDCPluginRunsHosted(t *testing.T) {
	pkg, err := kit.LoadDir("oidc")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kit.Pack(pkg)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := kit.LoadPkgBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	h := &oidcHost{fixtureHost: fixtureHost{kv: map[string][]byte{}}, key: key}
	engine := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer engine.Close()
	rt, err := plugins.HostedRuntimeFactory(engine)(plugins.Installed{ID: packed.Manifest.ID, Manifest: packed.Manifest, Host: h, Files: func(p string) ([]byte, bool) { v, ok := packed.Files[p]; return v, ok }})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	r, err := rt.Call(context.Background(), plugins.Request{Method: "POST", Path: "/ether/sign-in/start",
		Body: json.RawMessage(`{"callbackUrl":"https://ether.example.com/ether/api/auth/sign-in/ether.oidc/callback","state":"s1"}`)})
	if err != nil || r.Status != 200 {
		t.Fatalf("start: %d %s %v", r.Status, r.Body, err)
	}
	var started struct {
		RedirectURL string `json:"redirectUrl"`
		Data        string `json:"data"`
	}
	if json.Unmarshal(r.Body, &started) != nil || !strings.HasPrefix(started.RedirectURL, "https://auth.example.com/authorize?") ||
		!strings.Contains(started.RedirectURL, "state=s1") || !strings.Contains(started.RedirectURL, "code_challenge_method=S256") || started.Data == "" {
		t.Fatalf("start answer: %s", r.Body)
	}
	u, _ := url.Parse(started.RedirectURL)
	h.nonce = u.Query().Get("nonce")
	body, _ := json.Marshal(map[string]any{"callbackUrl": "https://ether.example.com/ether/api/auth/sign-in/ether.oidc/callback",
		"query": map[string]string{"code": "c", "state": "s1"}, "data": started.Data, "signedOutUrl": "https://ether.example.com/ether/?local=1"})
	r, err = rt.Call(context.Background(), plugins.Request{Method: "POST", Path: "/ether/sign-in/complete", Body: body})
	if err != nil || r.Status != 200 || !strings.Contains(string(r.Body), `"externalId":"https://auth.example.com|user-1"`) {
		t.Fatalf("complete: %d %s %v", r.Status, r.Body, err)
	}
	r, err = rt.Call(context.Background(), plugins.Request{Method: "POST", Path: "/ether/sign-in/verify", Body: json.RawMessage(`{"username":"a","password":"b"}`)})
	if err != nil || r.Status != 200 || !strings.Contains(string(r.Body), `"active":false`) {
		t.Fatalf("verify: %d %s %v", r.Status, r.Body, err)
	}
}
