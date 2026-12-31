package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// Films of a library folder that has the web address of the service behind its
// mount. They are plain media links whose service the owner named, so it may be
// in the home network or on this machine. A redirect elsewhere must be public.

// folderPauses keeps the pauses of such services apart from those of the owner's
// links and debrid titles, which may be on the same host.
const folderPauses = "folder"

// limitKey is the name that limits, pauses and counts of a server go by. The service
// behind a folder has its own, also where debrid titles or links use the same server.
func (p Payload) limitKey(server string) string {
	if server == "" || p.folder == nil {
		return server
	}
	return folderPauses + ":" + server
}

// folderPayload is the media link of the file rel below the address.
func folderPayload(a webfolder.Grant, rel string) (Payload, bool) {
	link, ok := a.File(rel)
	return Payload{Kind: KindHTTP, MediaLink: true, Link: link, URL: link, Path: rel, folder: &folderLink{grant: a}}, ok
}

// prepareFolder applies the rules of a folder's address to a request. The login
// goes to the service itself and is dropped on a redirect away from it, like
// the headers of an add-on (dropHeadersAcrossOrigins).
func prepareFolder(req *http.Request, a webfolder.Address) *http.Request {
	ctx := safefetch.WithoutMediaURLPolicy(req.Context())
	// A request may start at the host of an earlier redirect. That one gets no
	// way into the home network.
	ctx = safefetch.WithPrivateHTTPDirect(safefetch.WithLinkLocalBlocked(safefetch.WithTrustedOriginFor(ctx, a.URL(), req.URL.String())))
	if a.HomeOnly() {
		ctx = safefetch.WithHomeOnly(ctx)
	}
	req = req.WithContext(ctx)
	a.Authorize(req)
	return req
}

// OpenFolderAddress asks the address of a folder for n bytes at off of a file. The
// service may give fewer at a time. The error is a webfolder.Failure.
func (s *Service) OpenFolderAddress(ctx context.Context, a webfolder.Grant, rel string, off, n int64) (webfolder.Range, error) {
	none := webfolder.Range{}
	p, ok := folderPayload(a, rel)
	if !ok || off < 0 || n <= 0 {
		return none, webfolder.NotFound
	}
	ctx, stop := context.WithCancel(ctx)
	unbind := func() bool { return true }
	if a.Until != nil {
		unbind = context.AfterFunc(a.Until, stop)
	}
	end := func() { unbind(); stop() }
	r, body, err := s.folderRange(ctx, p, off, n)
	if err != nil {
		end()
		if a.Ended() {
			err = webfolder.Changed
		}
		return none, folderFailure(err)
	}
	return webfolder.Range{Body: &folderBody{body, end}, Length: min(n, r.last-r.first+1), Size: r.total}, nil
}

// folderBody ends its request when it is closed.
type folderBody struct {
	io.ReadCloser
	end func()
}

func (b *folderBody) Close() error {
	defer b.end()
	return b.ReadCloser.Close()
}

func (s *Service) folderRange(ctx context.Context, p Payload, off, n int64) (r contentRange, _ io.ReadCloser, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return r, nil, webfolder.NotFound
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	req.Header.Set("User-Agent", httpclient.UserAgent())
	s.direct.init()
	resp, err := s.directRequest(s.direct.primary, prepareDirect(req, p), p)
	if err != nil {
		return r, nil, err
	}
	r, ok := givenRange(resp)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		switch {
		case !ok || r.first != off:
			err = webfolder.NoRanges
		case r.total < off+n:
			err = webfolder.Different
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		err = webfolder.LoginRefused
	case http.StatusNotFound, http.StatusGone:
		err = webfolder.NotFound
	case http.StatusOK:
		if err = webfolder.NoRanges; emptyRange(resp) {
			err = webfolder.NoAnswer
		}
	default:
		err = webfolder.Broken
	}
	if err != nil {
		resp.Body.Close()
		return r, nil, err
	}
	return r, resp.Body, nil
}

func folderFailure(err error) webfolder.Failure {
	failure, ok := errors.AsType[webfolder.Failure](err)
	switch {
	case ok:
		return failure
	case errors.Is(err, safefetch.ErrNotHome):
		return webfolder.OpenLogin
	case errors.Is(err, safefetch.ErrBlocked):
		return webfolder.NotAllowed
	default:
		return webfolder.NoAnswer
	}
}
