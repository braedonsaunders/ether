package webfolder

import "io"

// Range is a part of a film on its way from a service.
type Range struct {
	Body   io.ReadCloser
	Length int64 // of this part, which may be less than was asked for
	Size   int64 // of the whole film
}
