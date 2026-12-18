package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

type shelfLabelProgram struct {
	Movie, Show      []string
	MovieLevels      []string
	OwnerCollections bool
}

func shelfLabelPolicy(rank TitleRankPolicy) shelfLabelProgram {
	viewer := rank.Viewer
	if !viewer.UseOwnerTags {
		return shelfLabelProgram{}
	}
	return shelfLabelProgram{viewer.Movie.IncludeCollectionNames, viewer.Show.IncludeCollectionNames, rank.LevelTypes[core.TypeMovie], viewer.UseOwnerCollectionLabels}
}

func (p shelfLabelProgram) configured() bool {
	return len(p.Movie)+len(p.Show) != 0
}

// Store both sides of the global label switch. The first or last tagged
// title changes which bands readers seek, without rewriting any other item.
func (p shelfLabelProgram) projection(d store.Dialect, key string) (string, []any) {
	if !p.configured() {
		return "0", nil
	}
	match := func(labels []string) (string, []any) {
		if len(labels) == 0 {
			return "FALSE", nil
		}
		q, args := sharefilter.OwnerTagMatchSQL([]string{key}, labels)
		if p.OwnerCollections {
			collection, bind := sharefilter.OwnerCollectionMatchSQL(d, key, labels)
			q += " OR " + collection
			args = append(args, bind...)
		}
		return q, args
	}
	movie := "FALSE"
	if len(p.MovieLevels) == 1 && p.MovieLevels[0] == "" {
		movie = "TRUE"
	} else if len(p.MovieLevels) != 0 {
		levels := make([]string, len(p.MovieLevels))
		for i, level := range p.MovieLevels {
			levels[i] = sqlString(level)
		}
		movie = "i.level IN (" + strings.Join(levels, ",") + ")"
	}
	movieMatch, movieArgs := match(p.Movie)
	showMatch, showArgs := match(p.Show)
	return "CASE WHEN " + movie + " THEN CASE WHEN " + movieMatch + " THEN 5 ELSE 4 END ELSE CASE WHEN " +
		showMatch + " THEN 1 ELSE 0 END END", append(movieArgs, showArgs...)
}

func (s *Service) shelfLabelBands(ctx context.Context, p shelfLabelProgram) ([]int, error) {
	if !p.configured() {
		return []int{0}, nil
	}
	active := func(labels []string) (string, []any) {
		if len(labels) == 0 {
			return "FALSE", nil
		}
		return sharefilter.OwnerTagMatchSQL(nil, labels)
	}
	movie, movieArgs := active(p.Movie)
	show, showArgs := active(p.Show)
	var movieActive, showActive bool
	if err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT "+movie+","+show, append(movieArgs, showArgs...)...).Scan(&movieActive, &showActive); err != nil {
		return nil, err
	}
	bands := make([]int, 0, 4)
	if !showActive {
		bands = append(bands, 0)
	}
	if len(p.Show) > 0 {
		bands = append(bands, 1)
	}
	if len(p.MovieLevels) > 0 {
		if !movieActive {
			bands = append(bands, 4)
		}
		if len(p.Movie) > 0 {
			bands = append(bands, 5)
		}
	}
	return bands, nil
}
