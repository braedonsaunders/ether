package debrid

import (
	"net/http"
	"strconv"
	"strings"
)

// contentRange describes a byte interval. A zero total means unknown and
// first == -1 denotes an unsatisfied range (the "bytes */size" form).
type contentRange struct {
	first, last, total int64
}

func parseContentRange(v string) (contentRange, bool) {
	unit, value, _ := strings.Cut(strings.Trim(v, " \t"), " ")
	interval, total, ok := strings.Cut(strings.TrimLeft(value, " "), "/")
	if !strings.EqualFold(unit, "bytes") || !ok {
		return contentRange{}, false
	}

	var size uint64
	if total != "*" {
		var err error
		size, err = strconv.ParseUint(total, 10, 63)
		if err != nil {
			return contentRange{}, false
		}
	}
	if interval == "*" && total != "*" {
		return contentRange{first: -1, last: -1, total: int64(size)}, true
	}

	from, to, _ := strings.Cut(interval, "-")
	first, firstErr := strconv.ParseUint(from, 10, 63)
	last, lastErr := strconv.ParseUint(to, 10, 63)
	// A media reader checks the reported total against the expected file
	// size before it validates the interval against that size.
	if firstErr != nil || lastErr != nil || last < first || (total != "*" && size == 0) {
		return contentRange{}, false
	}
	return contentRange{int64(first), int64(last), int64(size)}, true
}

func (r contentRange) satisfies(start, end, size int64) bool {
	return r.first == start && r.last == end && r.total == size
}

// startRange is the interval of an answer to a request for a file's first
// bytes. A host may return more than was asked for, but it must start at zero
// and be consistent.
func startRange(resp *http.Response) (contentRange, bool) {
	r, ok := givenRange(resp)
	return r, ok && r.first == 0
}

// givenRange is a range of a film of known size, as long as the answer says.
func givenRange(resp *http.Response) (contentRange, bool) {
	r, ok := parseContentRange(resp.Header.Get("Content-Range"))
	return r, ok && r.first >= 0 && r.total > 0 && r.last < r.total && (resp.ContentLength <= 0 || resp.ContentLength-1 == r.last-r.first)
}
