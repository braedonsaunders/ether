package subtitles

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// napisy24Fake answers like CheckSubAgent.php. The answer shape follows the
// replies documented by existing clients: a status line with facts, "||",
// then a zip.
type napisy24Fake struct {
	mu     sync.Mutex
	files  map[string][]byte // "hash size" -> zip
	status string            // forced status line, e.g. "login error"
	asked  []string
	// search answers webapi.php; empty serves 404.
	search string
}

func (f *napisy24Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet && r.URL.Path == napisy24SearchPath && f.search != "" {
		f.asked = append(f.asked, "search "+r.URL.RawQuery)
		_, _ = io.WriteString(w, f.search)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != napisy24AgentPath {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	p := r.PostForm
	f.asked = append(f.asked, strings.Join([]string{p.Get("postAction"), p.Get("ua"), p.Get("ap"), p.Get("fh"), p.Get("fs"), p.Get("fn"), p.Get("n24pref")}, " "))
	if f.status != "" {
		_, _ = io.WriteString(w, f.status)
		return
	}
	public := p.Get("ua") == napisy24PublicUser && p.Get("ap") == napisy24PublicPassword
	if !public {
		_, _ = io.WriteString(w, "login error")
		return
	}
	z, ok := f.files[p.Get("fh")+" "+p.Get("fs")]
	if !ok {
		_, _ = io.WriteString(w, "OK-0|res:|time:|fps:|imdb:0|")
		return
	}
	_, _ = io.WriteString(w, "OK-2|res:1920x800|time:02:52:35|fps:23.976|imdb:33764258|ftitle:|fyear:|fwstawil:x|ftlumacz:Tłumacz|napisId:134075|lp:1|tlId:||")
	_, _ = w.Write(z)
}

func zipFiles(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f[0])
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(f[1]))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func napisy24Service(t *testing.T, f http.Handler) (*Service, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	svc := New(Options{
		Napisy24:    config.Napisy24{Enabled: true},
		CacheDir:    t.TempDir(),
		Napisy24URL: srv.URL,
		HTTPClient:  srv.Client(),
	})
	return svc, srv
}

const (
	n24Hash = "8e245d9679d31e12"
	n24Size = int64(12909756)
)

func TestNapisy24SearchAndDownloadMicroDVD(t *testing.T) {
	// MicroDVD in Windows-1250 without its own frame-rate line: the rate
	// comes from the answer's fps fact.
	body, _ := charmap.Windows1250.NewEncoder().String("{24}{72}Zażółć gęślą jaźń|/druga linia\r\n{96}{}Bez końca\r\n")
	f := &napisy24Fake{files: map[string][]byte{
		n24Hash + " 12909756": zipFiles(t, [2]string{"Napisy24.pl.url", "[InternetShortcut]"}, [2]string{"film.txt", body}),
	}}
	svc, _ := napisy24Service(t, f)
	title := &core.Title{Key: core.MovieKey(1368337), Type: core.TypeMovie}
	const release = "The.Odyssey.2026.1080p.BluRay.x264-GRP.mkv"
	ctx := context.Background()

	if !svc.Enabled() || !svc.SearchNeedsHash() {
		t.Fatal("Napisy24 must enable search and ask for the file hash")
	}
	cands, err := svc.SearchOnDemandWithHash(ctx, title, "pl", release, strings.ToUpper(n24Hash), n24Size)
	if err != nil || len(cands) != 1 {
		t.Fatalf("search: %+v %v", cands, err)
	}
	c := cands[0]
	if c.ProviderID != config.SubtitleProviderNapisy24 || c.Provider != "Napisy24" || !c.HashMatch || c.Language != "pl" || c.Release != release || c.Uploader != "Tłumacz" {
		t.Fatalf("candidate: %+v", c)
	}
	if want := "CheckSub " + napisy24PublicUser + " " + napisy24PublicPassword + " " + n24Hash + " 12909756 " + release + " 1"; f.asked[0] != want {
		t.Fatalf("asked %q, want %q", f.asked[0], want)
	}
	st, err := svc.DownloadOnDemand(ctx, title, c.FileID)
	if err != nil || st.Language != "pl" || st.ProviderTitle != "Napisy24" {
		t.Fatalf("pick: %+v %v", st, err)
	}
	if len(f.asked) != 1 {
		t.Fatalf("the pick asked Napisy24 again: %v", f.asked)
	}
	rc, _, err := svc.OpenFormat(st.ExternalURL, "srt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	for _, want := range []string{"00:00:01,001 --> 00:00:03,003", "Zażółć gęślą jaźń\n<i>druga linia</i>", "00:00:04,004 --> 00:00:09,004", "Bez końca"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("subtitle lacks %q:\n%s", want, got)
		}
	}
}

func TestNapisy24SkipsWithoutHashOrPolish(t *testing.T) {
	f := &napisy24Fake{}
	svc, _ := napisy24Service(t, f)
	title := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	ctx := context.Background()
	for _, tc := range []struct {
		lang, hash string
		size       int64
	}{
		{"en", n24Hash, n24Size},
		{"pl", "", 0},
		{"pl", "not-a-hash", n24Size},
		{"pl", n24Hash, 0},
	} {
		if c, err := svc.searchNapisy24(ctx, title, tc.lang, "x.mkv", tc.hash, tc.size); err != nil || c != nil {
			t.Fatalf("%+v: %+v %v", tc, c, err)
		}
	}
	if len(f.asked) != 0 {
		t.Fatalf("asked without need: %v", f.asked)
	}
	// A miss is remembered: the same file is not asked about twice.
	for range 2 {
		if c, err := svc.searchNapisy24(ctx, title, "pl", "x.mkv", n24Hash, n24Size); err != nil || c != nil {
			t.Fatalf("miss: %+v %v", c, err)
		}
	}
	if len(f.asked) != 1 {
		t.Fatalf("asked %d times for one missing file", len(f.asked))
	}
}

func TestNapisy24Statuses(t *testing.T) {
	title := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	for status, wantErr := range map[string]bool{
		"OK-0":                        false,
		"OK-1|res:Note to developer|": false,
		"OK-3|napisId:0|":             false,
		"OK-2|napisId:1|||not a zip":  true,
		"login error":                 true,
		"<html>maintenance</html>":    true,
	} {
		svc, _ := napisy24Service(t, &napisy24Fake{status: status})
		c, err := svc.searchNapisy24(context.Background(), title, "pl", "x.mkv", n24Hash, n24Size)
		if (err != nil) != wantErr || c != nil {
			t.Errorf("%q: %+v %v", status, c, err)
		}
		if strings.Contains(status, "html") && err != nil && strings.Contains(err.Error(), "maintenance") {
			t.Errorf("error repeats the body: %v", err)
		}
	}
}

const n24Search = `<subtitle><id>1</id><title>The Matrix</title><imdb>tt0133093</imdb><release>1080p.BluRay</release><language>pl</language><time>02:16:17|||</time><fps>23.976</fps></subtitle>`

func TestNapisy24ConnectionTest(t *testing.T) {
	for search, ok := range map[string]bool{n24Search: true, napisy24NoResults: true, "<html>maintenance</html>": false, "": false} {
		// The title search needs no account, so a refused one does not matter.
		srv := httptest.NewServer(&napisy24Fake{status: "login error", search: search})
		if err := testNapisy24(context.Background(), srv.Client(), srv.URL); (err == nil) != ok {
			t.Errorf("%q: %v", search, err)
		}
		srv.Close()
	}
}

func TestProviderKeptCacheByteBudget(t *testing.T) {
	svc := New(Options{CacheDir: t.TempDir()})
	now := time.Unix(1_800_000_000, 0)
	svc.now = func() time.Time { return now }
	item := bytes.Repeat([]byte("x"), providerKeepItemMax)
	n := providerKeepBytes/providerKeepItemMax + 1
	for i := range n {
		now = now.Add(time.Second)
		svc.keepProviderSubtitle(fmt.Sprintf("k%d", i), item)
	}
	total := 0
	for _, v := range svc.providerKept {
		total += len(v.srt)
	}
	if total > providerKeepBytes {
		t.Fatalf("kept %d bytes, budget %d", total, providerKeepBytes)
	}
	if svc.keptProviderSubtitle("k0") != nil || svc.keptProviderSubtitle(fmt.Sprintf("k%d", n-1)) == nil {
		t.Fatal("the oldest entry must go first and the newest stay")
	}
	svc.keepProviderSubtitle("huge", make([]byte, providerKeepItemMax+1))
	if svc.keptProviderSubtitle("huge") != nil {
		t.Fatal("an entry over the per-item limit must not be kept")
	}
}
