// Package photos serves pictures from the owner's folders.
package photos

import (
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
)

// Is reports whether a title is a picture from a Photos library.
func Is(t frontend.Title) bool {
	return t.Key.IsLocalFileKey() && t.MediaClass == frontend.MediaClassPhoto
}

// MIME names a picture's type by its file name.
func MIME(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

// Serve writes a picture's original file and closes it.
func Serve(w http.ResponseWriter, r *http.Request, media *frontend.KindMedia, attachment bool) {
	defer func() { _ = media.Close() }()
	mediasafety.SetHeaders(w)
	w.Header().Set("Content-Type", media.MIME)
	w.Header().Set("Cache-Control", "private, no-cache")
	disposition := "inline"
	if attachment {
		disposition = "attachment"
	}
	if value := mime.FormatMediaType(disposition, map[string]string{"filename": media.Name}); value != "" {
		w.Header().Set("Content-Disposition", value)
	}
	http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(media, 0, media.Size))
}
