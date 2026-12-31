package debrid

import (
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// folderPlay knows all requests of a play that reads from the address of a folder.
type folderPlay struct {
	source      *httpSource
	start, tail *webfolder.Piece // of the film, asked for with the comparison
}

// stop ends all requests, and no other one starts.
func (p *folderPlay) stop() {
	if p == nil {
		return
	}
	p.start.Stop()
	p.tail.Stop()
}

func (p *folderPlay) wait() {
	if p != nil {
		p.start.Wait()
		p.tail.Wait()
	}
}
