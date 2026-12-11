package problems

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/logredact"
)

// Server errors come from the in-memory log the Logs page already keeps
// (Options.Logs). Nothing is added to the logger, so a log call costs what
// it did before; a loop reads the new error records once a minute. One
// error is noise: a problem opens only once the same message, from the
// same part of Ether, repeats ServerErrorRepeats times in
// ServerErrorWindow.
const (
	ServerErrorRepeats = 3
	ServerErrorWindow  = 15 * time.Minute
	// serverErrorScanEvery is how often the log is read.
	serverErrorScanEvery = time.Minute
	// maxErrorScan bounds the records read per scan (the newest win).
	maxErrorScan = 500
)

var (
	reQuoted = regexp.MustCompile(`"[^"]*"|'[^']*'|“[^”]*”`)
	reNumber = regexp.MustCompile(`\d+`)
	reSpaces = regexp.MustCompile(`\s+`)
)

// errorFingerprint folds the parts of a message that change between
// repeats (numbers, ids, quoted values, links, addresses) so repeats group.
func errorFingerprint(msg string) string {
	s := strings.ToLower(msg)
	s = reURL.ReplaceAllString(s, "~")
	s = reQuoted.ReplaceAllString(s, "~")
	s = reIPv4.ReplaceAllString(s, "~")
	s = reOpaque.ReplaceAllString(s, "~")
	s = reNumber.ReplaceAllString(s, "#")
	return strings.TrimSpace(reSpaces.ReplaceAllString(s, " "))
}

// playAttrs mark a record about one Play; the playback detectors cover
// those.
var playAttrs = []string{"session", "sessionId", "session_id", "playId", "play_id"}

// serverErrorLine reports whether a log record counts towards a server
// error problem.
func serverErrorLine(l LogLine) bool {
	if !strings.EqualFold(l.Level, "ERROR") || strings.TrimSpace(l.Msg) == "" {
		return false
	}
	if strings.EqualFold(l.Attrs["component"], "problems") {
		return false
	}
	for _, k := range playAttrs {
		if l.Attrs[k] != "" {
			return false
		}
	}
	return true
}

func (s *Service) serverErrorLoop(ctx context.Context) {
	// The first scan reads everything already in the log, startup included.
	var since time.Time
	tick := time.NewTicker(serverErrorScanEvery)
	defer tick.Stop()
	for {
		since = s.scanServerErrors(ctx, since)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type errorGroup struct {
	area, msg, err string
	first, last    time.Time
	lines          int
	count          int
	open           bool
}

// scanServerErrors reads the error records logged after since, groups
// them by area and fingerprint, and reports the groups that repeated
// enough. It returns the time of the newest record read.
func (s *Service) scanServerErrors(ctx context.Context, since time.Time) time.Time {
	if s.opts.Logs == nil {
		return since
	}
	lines := s.opts.Logs(since, s.now(), maxErrorScan, func(l LogLine) bool {
		return l.At.After(since) && serverErrorLine(l)
	})
	groups := map[string]*errorGroup{}
	var order []string
	for _, l := range lines {
		if l.At.After(since) {
			since = l.At
		}
		area := strings.ToLower(cmp.Or(strings.TrimSpace(l.Attrs["component"]), "server"))
		id := serverErrorID(area, errorFingerprint(l.Msg))
		g := groups[id]
		if g == nil {
			g = &errorGroup{area: area, first: l.At}
			groups[id] = g
			order = append(order, id)
		}
		g.msg, g.err, g.last = l.Msg, cmp.Or(l.Attrs["err"], l.Attrs["error"]), l.At
		g.lines++
		if n, ok := s.countTowards(key(TypeServerError, id), l.At, ServerErrorRepeats, ServerErrorWindow); ok {
			g.open, g.count = true, n
		}
	}
	for _, id := range order {
		if g := groups[id]; g.open {
			s.reportServerError(ctx, id, g)
		}
	}
	return since
}

func serverErrorID(area, fingerprint string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(fingerprint))
	return fmt.Sprintf("log:%s:%016x", clip(area, 60), h.Sum64())
}

func (s *Service) reportServerError(ctx context.Context, id string, g *errorGroup) {
	msg := clip(logredact.String(g.msg), 300)
	detail := map[string]string{"message": msg}
	if g.err != "" {
		detail["error"] = g.err
	}
	text := "Ether logged this error again: " + msg
	if g.lines > 1 {
		text = fmt.Sprintf("Ether logged this error %d more times: %s", g.lines, msg)
	}
	s.Report(ctx, Occurrence{
		Type: TypeServerError, Subject: Subject{Kind: "log", ID: id, Name: componentName(g.area)}, At: g.last,
		Text: text, Detail: detail, Facts: map[string]string{"message": msg}, Count: g.count, Tally: g.lines,
		Correlate: []string{g.msg},
	})
}
