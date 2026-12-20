package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admins"
)

func TestRegisteredConsolePermissions(t *testing.T) {
	a := setupTestApp(t, true)
	for _, route := range a.adminRoutes.Routes() {
		if !strings.HasPrefix(route.Pattern, "/api/") {
			continue
		}
		p := admins.Permission(route.Method, route.Pattern)
		if p != admins.OwnerOnly && p != admins.ConsoleRead && !admins.Known(p) {
			t.Errorf("classify %s %s", route.Method, route.Pattern)
		}
		// Remote image reads submit their URL in a JSON body so it stays out
		// of the request path. They still use the console's auth and CSRF checks.
		remoteImageRead := route.Method == http.MethodPost && route.Pattern == "/api/image/remote"
		if route.Method != http.MethodGet && route.Method != http.MethodHead && !remoteImageRead && p == admins.ConsoleRead {
			t.Errorf("unrestricted write %s %s", route.Method, route.Pattern)
		}
	}
}

// The owner's Unblock (which makes the vault forget a rejected verdict, so
// that content may be downloaded again) is a source-management write: the owner and delegated admins with
// sources.manage may use it; read-only source access and other roles may
// not.
func TestUnblockNeedsSourceManagement(t *testing.T) {
	a := setupTestApp(t, true)
	var found bool
	for _, route := range a.adminRoutes.Routes() {
		if route.Method != http.MethodDelete || !strings.HasSuffix(route.Pattern, "/blocklist/{id}") {
			continue
		}
		found = true
		if p := admins.Permission(route.Method, route.Pattern); p != "sources.manage" {
			t.Fatalf("%s %s needs %q, want sources.manage", route.Method, route.Pattern, p)
		}
		for _, tc := range []struct {
			role admins.Role
			want bool
		}{
			{admins.Role{FullAccess: true}, true},
			{admins.Role{Permissions: []string{"sources.manage"}}, true},
			{admins.Role{Permissions: []string{"sources.view"}}, false},
			{admins.Role{Permissions: []string{"library.manage", "viewers.manage"}}, false},
			{admins.Role{}, false},
		} {
			if got := tc.role.Allows(route.Method, route.Pattern); got != tc.want {
				t.Errorf("role %+v: allowed %v, want %v", tc.role, got, tc.want)
			}
		}
	}
	if !found {
		t.Fatal("no Unblock route registered")
	}
}
