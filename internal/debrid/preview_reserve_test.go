package debrid

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func previewTestFile(t *testing.T, kind string, opts EngineOptions) *httpSource {
	t.Helper()
	account := newEntry(config.DebridProvider{ID: "account", Name: "display", Kind: kind, Enabled: true, BaseURL: "https://debridge.example"}, 1)
	account.p = &fakeProvider{}
	service := &Service{entries: []*entry{account}, now: time.Now}
	opts.BlockSize = testBlock
	e := NewEngine(service, opts)
	t.Cleanup(func() { e.Close() })
	f := e.newFile("film", Payload{Provider: "account", Kind: kind, Size: previewFilmSize, Path: "film.mkv", URL: "https://media.example/file"})
	t.Cleanup(f.cancel)
	return &httpSource{f: f, ctx: f.ctx}
}

func TestPreviewReserve(t *testing.T) {
	for _, provider := range previewProviders {
		t.Run(provider, func(t *testing.T) {
			s := previewTestFile(t, provider, EngineOptions{})
			key := provider
			if key == config.DebridDebridge {
				key += "|debridge.example"
			}
			if got := s.PreviewService(); got != key {
				t.Fatalf("service %q, want %q", got, key)
			}
			f := s.f
			f.mem.Add(42, make([]byte, testBlock))
			f.mem.Add(44, make([]byte, testBlock))
			f.stored[43] = true
			if !s.PreviewReserve(42*testBlock+1, 43*testBlock) || s.PreviewReserve(42*testBlock, 45*testBlock) || s.PreviewReserve(-1, 1) || s.PreviewReserve(0, 0) || s.PreviewReserve(f.size-1, f.size+1) {
				t.Fatal("reserve must be unbroken and belong to this file")
			}
		})
	}
}

func TestPreviewDiskReserve(t *testing.T) {
	disk, err := segcache.Open(t.TempDir(), 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { disk.Close() })
	s := previewTestFile(t, config.DebridRealDebrid, EngineOptions{Cache: disk})
	f := s.f
	data := make([]byte, testBlock)
	f.store(42, data)
	f.store(43, data)
	if !s.PreviewReserve(42*testBlock, 44*testBlock) {
		t.Error("ignored a previous play of the same file")
	}
	other := f.tag
	other[0]++
	if err := disk.PutParts(f.id, f.segment(43), other[:], data); err != nil {
		t.Fatal(err)
	}
	if s.PreviewReserve(42*testBlock, 44*testBlock) {
		t.Error("counted a replacement file")
	}
}
