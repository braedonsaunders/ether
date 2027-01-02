// Package webdav exposes a viewer-scoped, read-only virtual filesystem.
package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

type Frontend struct{}

func (Frontend) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: "webdav", Name: "Files", Version: "1.0", Clients: []string{"Infuse", "VLC", "Kodi", "rclone"}, SettingsSchema: frontend.AccountSchema("files")}
}
func (Frontend) Mount(_ context.Context, host frontend.Host) (frontend.Instance, error) {
	if host.Identity == nil || host.Experience == nil || host.Sessions == nil {
		return nil, errors.New("webdav requires identity, experience and sessions")
	}
	i := &instance{host: host}
	i.directories.ctx, i.directories.cancel = context.WithCancel(context.Background())
	if err := i.registerRoutes(); err != nil {
		i.directories.cancel()
		return nil, err
	}
	return i, nil
}

// RegisteredRoutes enumerates the same routes mounted at runtime.
func RegisteredRoutes() ([]route.Route, error) {
	i := &instance{}
	if err := i.registerRoutes(); err != nil {
		return nil, err
	}
	return i.router.Routes(), nil
}

func (i *instance) registerRoutes() error {
	i.router = &route.Router{}
	for _, method := range []string{"OPTIONS", "PROPFIND", "GET", "HEAD"} {
		if err := i.router.Handle(method, "/{path...}", http.HandlerFunc(i.serve)); err != nil {
			return err
		}
	}
	return nil
}

type instance struct {
	host        frontend.Host
	router      *route.Router
	directories directoryCache
}

func (i *instance) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/webdav" {
			fwdPrefix := ""
			if origin, ok := i.host.Origin(r); ok {
				fwdPrefix = origin.Prefix
			}
			target := clientnet.RedirectPath(fwdPrefix, "/webdav", "/")
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/webdav/") {
			r = r.Clone(r.Context())
			u := *r.URL
			u.Path = strings.TrimPrefix(u.Path, "/webdav")
			r.URL = &u
		}
		i.router.ServeHTTP(w, r)
	})
}
func (Frontend) ReservedPaths() []string { return []string{"/webdav"} }

func (*instance) Listeners() []frontend.ListenerSpec {
	return frontend.SharedListenerSpecs(Frontend{}.ReservedPaths())
}
func (*instance) Discovery() []frontend.Announcer { return nil }
func (*instance) Status(context.Context) frontend.Status {
	return frontend.Status{TargetVersion: "RFC 4918", Conformance: "partial"}
}
func (i *instance) Close(context.Context) error {
	i.directories.mu.Lock()
	i.directories.cancel()
	i.directories.mu.Unlock()
	i.directories.work.Wait()
	return nil
}
func (i *instance) Routes() []route.Route { return i.router.Routes() }

var (
	errUnknownPassword = errors.New("this is no app password for Files")
	errOtherViewer     = errors.New("the username isn't that of the app password's viewer")
)

// names reports that name is the viewer's number, which the account page shows
// for this, or a name the viewer goes by in Ether.
func names(viewer *frontend.Viewer, name string) bool {
	return name != "" && (name == strconv.FormatInt(viewer.ID, 10) ||
		slices.ContainsFunc([]string{viewer.Username, viewer.ProfileName, viewer.Title, viewer.Email}, func(own string) bool {
			return strings.EqualFold(name, strings.TrimSpace(own))
		}))
}

func (i *instance) authenticate(r *http.Request) (*frontend.Viewer, frontend.Device, string, error) {
	username, token, ok := r.BasicAuth()
	if !ok || username == "" || token == "" {
		return nil, frontend.Device{}, "", errors.New("missing app password")
	}
	viewer, err := i.host.Identity.Resolve(r.Context(), token)
	if errors.Is(err, frontend.ErrIdentityUnavailable) {
		return nil, frontend.Device{}, "", err
	}
	if err != nil || viewer == nil {
		return nil, frontend.Device{}, "", errUnknownPassword
	}
	// The app password alone says whose it is. The name is checked so that a
	// player set up for somebody else doesn't quietly show the wrong library.
	if !names(viewer, strings.TrimSpace(username)) {
		return nil, frontend.Device{}, "", errOtherViewer
	}
	sum := sha256.Sum256([]byte(token))
	device := frontend.Device{ID: "webdav-" + hex.EncodeToString(sum[:16]), Client: "WebDAV", Product: "WebDAV"}
	return viewer, device, token, nil
}
func (i *instance) serve(w http.ResponseWriter, r *http.Request) {
	mediasafety.SetHeaders(w)
	viewer, device, credential, err := i.authenticate(r)
	if frontend.SignInUnanswered(w, err) {
		return
	}
	if err != nil {
		// Players ask without a sign-in first. Neither the name nor the
		// password is written down: either may be the other one, mistyped.
		if i.host.Log != nil && (errors.Is(err, errUnknownPassword) || errors.Is(err, errOtherViewer)) {
			i.host.Log.Info("WebDAV sign-in refused", "reason", err.Error())
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="Ether WebDAV", charset="UTF-8"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if i.host.ClientSeen != nil {
		i.host.ClientSeen(device.ID)
	}
	w.Header().Set("DAV", "1")
	w.Header().Set("Allow", "OPTIONS, PROPFIND, GET, HEAD")
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	i.handleFile(w, r, viewer, device, credential)
}
