package webclient

import (
	"strings"
	"testing"
)

func TestWithVelaSignOnEncodesTheLink(t *testing.T) {
	page := []byte(`<!doctype html><html><head><title>Vela</title></head><body></body></html>`)
	out := string(withVelaSignOn(page, `https://ether.example.com/ether/me?open=vela&sso=1</script><script>alert(1)`))
	if strings.Contains(out, "</script><script>alert") {
		t.Fatalf("link escaped the script: %s", out)
	}
	if !strings.Contains(out, `</script>`) || !strings.Contains(out, "ether-sso-auto") {
		t.Fatalf("missing sign-on script: %s", out)
	}
	if i, j := strings.Index(out, "ether-sso-auto"), strings.Index(out, "</head>"); i < 0 || i > j {
		t.Fatal("script is not in the head")
	}
}
