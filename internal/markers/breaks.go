package markers

import (
	"database/sql"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("markers_breaks", 1, `CREATE TABLE markers_breaks_cache(release_key TEXT NOT NULL, version INTEGER NOT NULL, duration_ms INTEGER NOT NULL, points TEXT NOT NULL, analyzed_at INTEGER NOT NULL, PRIMARY KEY(release_key,version));`)
	// The bandwidth of analysing files ahead of their airing, which Ether no longer does.
	store.Register("markers_breaks", 2, `CREATE TABLE markers_breaks_budget(day TEXT PRIMARY KEY,reserved_bytes INTEGER NOT NULL,read_bytes INTEGER NOT NULL);`)
}

const BreakConfidence = 0.90

// Version 3 stores evidence before channel-specific selection.
const breakVersion = 3
const breakEdgeMS = 60000

type BreakPoint struct {
	AtMS       int64   `json:"atMs"`
	Source     string  `json:"source"`
	Confidence float64 `json:"confidence"`
}

// BreakInput names the source that an episode plays from. ReleaseKey binds its
// revision, payload, file and duration, never just a catalogue key.
type BreakInput struct {
	Key        core.RatingKey
	ReleaseKey string
	ReleaseID  string
	Revision   string
	Info       core.MediaInfo
}

// BreakStore keeps the act breaks that were seen while episodes played. Nothing is
// ever opened or read to look for them.
type BreakStore struct{ DB *sql.DB }

var actLabel = regexp.MustCompile(`(?i)^(act\s*[0-9ivx]+|act[ -]?break\s*[0-9]*|commercial[ -]?break\s*[0-9]*|part\s*[0-9]+)$`)

// Generic chapter numbers, intros and credits are deliberately not evidence.
func ChapterBreaks(info core.MediaInfo) []BreakPoint {
	var out []BreakPoint
	for _, ch := range info.Chapters {
		if actLabel.MatchString(strings.TrimSpace(ch.Title)) {
			out = append(out, BreakPoint{ch.Start.Milliseconds(), "chapters", 0.99})
		}
	}
	return normalizeBreakPoints(out, info.Duration.Milliseconds())
}

type breakRun struct{ start, end float64 }
type breakSignals struct{ black, silent []breakRun }

func breakTimeMS(seconds float64) int64 {
	return int64(math.Round(seconds * 1000))
}

func combineBreakSignals(s breakSignals, duration time.Duration) []BreakPoint {
	type interval struct{ start, end int64 }
	silence := make([]interval, 0, len(s.silent))
	for _, run := range s.silent {
		silence = append(silence, interval{breakTimeMS(run.start), breakTimeMS(run.end)})
	}
	sort.Slice(silence, func(i, j int) bool { return silence[i].start < silence[j].start })
	latestEnd := make([]int64, len(silence))
	for i, run := range silence {
		latestEnd[i] = run.end
		if i > 0 {
			latestEnd[i] = max(latestEnd[i], latestEnd[i-1])
		}
	}
	var out []BreakPoint
	for _, b := range s.black {
		start, end := breakTimeMS(b.start), breakTimeMS(b.end)
		length := end - start
		if length < 300 || length > 3000 {
			continue
		}
		// Search only runs that could provide the required 80% overlap.
		required := (4*length + 4) / 5
		first := sort.Search(len(silence), func(i int) bool { return latestEnd[i] >= start+required })
		for _, audio := range silence[first:] {
			if audio.start > end-required {
				break
			}
			overlap := min(end, audio.end) - max(start, audio.start)
			if overlap < required {
				continue
			}
			out = append(out, BreakPoint{start + (length+1)/2, "detected", .91})
			break
		}
	}
	return normalizeBreakPoints(out, duration.Milliseconds())
}

// normalizeBreakPoints keeps the strongest observation at each timestamp.
func normalizeBreakPoints(points []BreakPoint, duration int64) []BreakPoint {
	var valid []BreakPoint
	for _, point := range points {
		if point.Confidence >= BreakConfidence && point.Confidence <= 1 &&
			duration >= 2*breakEdgeMS && point.AtMS >= breakEdgeMS && point.AtMS <= duration-breakEdgeMS {
			valid = append(valid, point)
		}
	}
	sort.SliceStable(valid, func(i, j int) bool {
		if valid[i].AtMS == valid[j].AtMS {
			return valid[i].Confidence > valid[j].Confidence
		}
		return valid[i].AtMS < valid[j].AtMS
	})
	unique := valid[:0]
	for _, point := range valid {
		if len(unique) == 0 || point.AtMS != unique[len(unique)-1].AtMS {
			unique = append(unique, point)
		}
	}
	return unique
}

// SelectBreaks solves the ordered K-point spacing problem with dynamic
// programming. It fills as many slots as spacing allows, ranking solutions of
// the same size by confidence and distance from ideal act lengths.
func SelectBreaks(points []BreakPoint, duration int64, k int, spacing int64) []BreakPoint {
	if k <= 0 || duration <= 0 {
		return nil
	}
	k = min(k, 256)
	spacing = max(spacing, breakEdgeMS)
	ps := normalizeBreakPoints(points, duration)
	if len(ps) == 0 {
		return nil
	}

	// For each point, record how many earlier points can precede it.
	predecessors := make([]int, len(ps))
	for i, p := range ps {
		if i > 0 {
			predecessors[i] = predecessors[i-1]
		}
		for predecessors[i] < i && p.AtMS-ps[predecessors[i]].AtMS >= spacing {
			predecessors[i]++
		}
	}

	// Each row keeps one back pointer per endpoint. Prefix winners let the
	// next row find its best eligible predecessor in constant time.
	prefix := make([]int, len(ps)+1)
	nextPrefix := make([]int, len(prefix))
	prefix[0], nextPrefix[0] = -1, -1
	scores := make([]float64, len(ps))
	nextScores := make([]float64, len(ps))
	var links [][]int
	last := -1
	for n := 1; n <= min(k, len(ps)); n++ {
		row := make([]int, len(ps))
		ideal := float64(duration) * float64(n) / float64(k+1)
		for i, p := range ps {
			previous := prefix[predecessors[i]]
			row[i] = previous
			nextPrefix[i+1] = nextPrefix[i]
			if n > 1 && previous < 0 {
				continue
			}
			score := p.Confidence - .01*math.Abs(float64(p.AtMS)-ideal)/float64(duration)
			if n > 1 {
				score += scores[previous]
			}
			nextScores[i] = score
			if best := nextPrefix[i]; best < 0 || score > nextScores[best] {
				nextPrefix[i+1] = i
			}
		}
		if nextPrefix[len(ps)] < 0 {
			break
		}
		links = append(links, row)
		last = nextPrefix[len(ps)]
		prefix, nextPrefix = nextPrefix, prefix
		scores, nextScores = nextScores, scores
	}

	selected := make([]BreakPoint, len(links))
	for n := len(links) - 1; n >= 0; n-- {
		selected[n] = ps[last]
		last = links[n][last]
	}
	return selected
}
