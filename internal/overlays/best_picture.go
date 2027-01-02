package overlays

import (
	_ "embed"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const bestPictureFirstUnlistedFilmYear = 2025

//go:embed best_picture.tsv
var bestPictureData string

var bestPictureIMDb, bestPictureTMDB = func() (map[string]struct{}, map[int64]struct{}) {
	imdb := make(map[string]struct{})
	tmdb := make(map[int64]struct{})
	for line := range strings.SplitSeq(bestPictureData, "\n") {
		if !strings.HasPrefix(line, "tt") {
			continue
		}
		fields := strings.SplitN(line, "\t", 4)
		if len(fields) != 4 {
			continue
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err == nil && id > 0 {
			imdb[fields[0]] = struct{}{}
			tmdb[id] = struct{}{}
		}
	}
	return imdb, tmdb
}()

func listedBestPicture(ids core.IDs) bool {
	_, byIMDb := bestPictureIMDb[ids.IMDB]
	_, byTMDB := bestPictureTMDB[ids.TMDB]
	return byIMDb || byTMDB
}
