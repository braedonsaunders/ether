package plugins

import (
	"archive/zip"
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/newznab"
)

func TestPluginStreamBesideIndexer(t *testing.T) {
	ctx := t.Context()
	env, rec, _ := setupFetchManyTestHost(t, []string{"127.0.0.1", "indexer.example.org"}, nil)
	if err := env.m.SetGrants(ctx, rec.ID, Grants{LocalHosts: []string{"127.0.0.1"}}); err != nil {
		t.Fatal(err)
	}
	payload := []byte("media")
	archive := dataZIP(t, "media.bin", zip.Store, payload)
	_, artwork, err := env.m.ArtworkNetworkPolicy(ctx, rec.ID, "http://127.0.0.1:8080/logo.png")
	if err != nil {
		t.Fatal(err)
	}

	allow := func(host, port string) error { return env.m.CheckNetworkHost(ctx, rec.ID, host, port) }
	env.m.deps.IsIndexerHost = func(host, port string) bool { return newznab.ServesAt("https://indexer.example.org", host, port) }
	if err := allow("indexer.example.org", "8080"); !errors.Is(err, errIndexerNetwork) {
		t.Fatalf("public indexer: %v", err)
	}
	checkStream := func(t *testing.T, pattern, route, port, target string) {
		ctx := t.Context()
		body := payload
		if pattern == "container" {
			body = archive
		}
		hits := 0
		client := &http.Client{Transport: dataRoundTripper(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			if r.URL.Path == "/redirect" {
				http.Redirect(w, r, target, http.StatusFound)
			} else {
				hits++
				if r.URL.Port() != "8080" {
					t.Errorf("unexpected request to %s", r.URL.Host)
				}
				http.ServeContent(w, r, "media.bin", time.Time{}, bytes.NewReader(body))
			}
			return w.Result(), nil
		})}
		raw := target
		if route == "redirect" {
			raw = "http://127.0.0.1:8080/redirect"
		}
		src := core.PlayableSource{Pattern: pattern, URL: raw, MIME: "application/octet-stream", KeepHeadersOnRedirect: []string{"127.0.0.1:8080"}}
		if pattern == "container" {
			src.URL = ""
			src.Container = &core.ContainerRef{Format: "zip", Member: "media.bin", Volumes: []core.VolumeRef{{URL: raw, Size: int64(len(archive))}}}
		}
		bs, err := kindstream.Open(ctx, src, kindstream.Deps{HTTP: client, AllowHost: allow})
		if port == "9696" {
			if hits != 0 || !errors.Is(err, errIndexerNetwork) {
				t.Fatalf("indexer requests=%d, error=%v", hits, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		defer bs.Close()
		got := make([]byte, len(payload))
		if _, err := bs.ReadAt(got, 0); err != nil || !bytes.Equal(got, payload) || hits == 0 {
			t.Fatalf("read %q (%d requests): %v", got, hits, err)
		}
	}
	for _, indexer := range []string{"http://127.0.0.1:9696", "http://localhost:9696"} {
		env.m.deps.IsIndexerHost = func(host, port string) bool { return newznab.ServesAt(indexer, host, port) }
		t.Run(indexer+"/host-wide", func(t *testing.T) {
			_, err := kindstream.Open(ctx, core.PlayableSource{Pattern: "range", URL: "http://127.0.0.1:8080/media.bin", KeepHeadersOnRedirect: []string{"127.0.0.1"}}, kindstream.Deps{AllowHost: allow})
			if !errors.Is(err, errIndexerNetwork) {
				t.Fatalf("host-wide header retention: %v", err)
			}
		})
		for _, port := range []string{"8080", "9696"} {
			target := "http://127.0.0.1:" + port + "/media.bin"
			t.Run(indexer+"/artwork/"+port, func(t *testing.T) {
				u, _ := url.Parse(target)
				_, err := artwork(ctx, u)
				if port == "9696" && !errors.Is(err, errIndexerNetwork) || port == "8080" && err != nil {
					t.Fatalf("artwork: %v", err)
				}
			})
			for _, pattern := range []string{"range", "download", "container"} {
				for _, route := range []string{"direct", "redirect"} {
					t.Run(indexer+"/"+pattern+"/"+route+"/"+port, func(t *testing.T) {
						checkStream(t, pattern, route, port, target)
					})
				}
			}
		}
	}
}
