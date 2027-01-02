package frontend

import "net/http"

// TellRelayed tells w, and every writer under it, that what follows is the
// finished answer of the server that holds a play. A writer that holds an
// answer back to change it takes a Relayed method, and passes that one on as
// it is: a second rewrite breaks the addresses, and the length is already said.
func TellRelayed(w http.ResponseWriter) {
	for w != nil {
		if held, ok := w.(interface{ Relayed() }); ok {
			held.Relayed()
		}
		inner, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = inner.Unwrap()
	}
}
