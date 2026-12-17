package mediabrowser

import (
	"strings"
	"testing"
)

func TestWithWebSignOnEscapesTheLink(t *testing.T) {
	page := []byte(`<!doctype html><html><head><title>Jellyfin</title></HEAD><body></body></html>`)
	out := string(withWebSignOn(page, `https://ether.example.com/ether/me?open=jellyfin&sso=1"><script>`))
	want := `<meta name="ether-sso" content="https://ether.example.com/ether/me?open=jellyfin&amp;sso=1&#34;&gt;&lt;script&gt;"></HEAD>`
	if !strings.Contains(out, want) || strings.Count(out, "<script>") != 0 {
		t.Fatalf("got %s", out)
	}
	if got := withWebSignOn([]byte("no head"), "https://ether.example.com/"); string(got) != "no head" {
		t.Fatalf("page without head changed: %q", got)
	}
}

func TestSingleSignOnHintIsPlainMarkdown(t *testing.T) {
	if got := markdownText("  [Pocket](ID)* <b>  "); got != "PocketID b" {
		t.Fatalf("markdownText = %q", got)
	}
	if len(loginHintSSO) != len(loginHintCopy) {
		t.Fatalf("%d hints for %d languages", len(loginHintSSO), len(loginHintCopy))
	}
	for i, hint := range loginHintSSO {
		if !strings.Contains(hint, "%[1]s") || !strings.Contains(hint, "](%[2]s)") {
			t.Errorf("hint %d lacks the name or link: %q", i, hint)
		}
	}
}
