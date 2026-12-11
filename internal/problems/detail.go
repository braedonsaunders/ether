package problems

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Timeline item types.
const (
	ItemOccurrence = "occurrence"
	ItemStatus     = "status"
	ItemPlay       = "play"
	ItemLog        = "log"
)

// maxTimeline caps a merged timeline; the newest items are kept.
const maxTimeline = 400

// TimelineItem is one line of a situation's merged timeline.
type TimelineItem struct {
	At      time.Time `json:"at"`
	Type    string    `json:"type"`
	Kind    string    `json:"kind,omitempty"`
	Level   string    `json:"level,omitempty"`
	Message string    `json:"message"`
	Detail  string    `json:"detail,omitempty"`
	Viewer  string    `json:"viewer,omitempty"`
	Title   string    `json:"title,omitempty"`
	PlayID  string    `json:"playId,omitempty"`
	Repeats int       `json:"repeats,omitempty"`
}

// PlayEntry is one event of a play's own timeline (Activity's play drawer).
type PlayEntry struct {
	At      time.Time
	Level   string
	Kind    string
	Message string
	Detail  string
}

// Detail is everything the Problems page shows about one situation.
type Detail struct {
	Situation   Situation      `json:"situation"`
	Timeline    []TimelineItem `json:"timeline"`
	Occurrences []Occurrence   `json:"occurrences"`
	// Errors are the distinct raw errors, newest first.
	Errors  []string    `json:"errors"`
	Fixes   []Fix       `json:"fixes"`
	Related []Situation `json:"related"`
}

// PlayIDs lists the plays a situation's occurrences name, newest first.
func PlayIDs(occ []Occurrence, max int) []string {
	var out []string
	for i := len(occ) - 1; i >= 0 && len(out) < max; i-- {
		id := occ[i].Details.SessionID
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// BuildDetail assembles a situation's page: its timeline merges the
// occurrences, status changes, log lines and the plays' own timelines in
// time order.
func BuildDetail(s Situation, occ []Occurrence, plays map[string][]PlayEntry, related []Situation) Detail {
	d := Detail{Situation: s, Occurrences: occ, Errors: []string{}, Fixes: Fixes(s), Related: related, Timeline: []TimelineItem{}}
	if d.Occurrences == nil {
		d.Occurrences = []Occurrence{}
	}
	if d.Related == nil {
		d.Related = []Situation{}
	}
	seenLog := map[string]bool{}
	for _, o := range occ {
		switch o.Kind {
		case KindOccurrence, "":
			d.Timeline = append(d.Timeline, TimelineItem{
				At: o.At, Type: ItemOccurrence, Level: "error", Message: o.Summary, Detail: o.Error,
				Viewer: o.Viewer, Title: o.Title, PlayID: o.Details.SessionID, Repeats: o.Repeats,
			})
		default:
			d.Timeline = append(d.Timeline, TimelineItem{At: o.At, Type: ItemStatus, Kind: o.Kind, Level: "info", Message: o.Summary})
		}
		for _, l := range o.Details.Logs {
			key := l.At.String() + l.Message + l.Attrs
			if seenLog[key] {
				continue
			}
			seenLog[key] = true
			d.Timeline = append(d.Timeline, TimelineItem{At: l.At, Type: ItemLog, Level: l.Level, Message: l.Message, Detail: l.Attrs})
		}
	}
	for id, entries := range plays {
		for _, e := range entries {
			d.Timeline = append(d.Timeline, TimelineItem{At: e.At, Type: ItemPlay, Kind: e.Kind, Level: e.Level, Message: e.Message, Detail: e.Detail, PlayID: id})
		}
	}
	slices.SortStableFunc(d.Timeline, func(a, b TimelineItem) int { return a.At.Compare(b.At) })
	if len(d.Timeline) > maxTimeline {
		d.Timeline = d.Timeline[len(d.Timeline)-maxTimeline:]
	}
	for i := len(occ) - 1; i >= 0 && len(d.Errors) < 10; i-- {
		if e := strings.TrimSpace(occ[i].Error); e != "" && !slices.Contains(d.Errors, e) {
			d.Errors = append(d.Errors, e)
		}
	}
	if e := strings.TrimSpace(s.LastError); e != "" && !slices.Contains(d.Errors, e) {
		d.Errors = append([]string{e}, d.Errors...)
	}
	return d
}

// Redact returns d with free text passed through redact: errors, summaries,
// log lines and play events. Viewer names, titles and release names stay,
// so the analysis can talk about them.
func Redact(d Detail, redact func(string) string) Detail {
	out := d
	out.Situation = redactSituation(d.Situation, redact)
	out.Errors = make([]string, len(d.Errors))
	for i, e := range d.Errors {
		out.Errors[i] = redact(e)
	}
	out.Timeline = make([]TimelineItem, len(d.Timeline))
	for i, item := range d.Timeline {
		item.Message, item.Detail = redact(item.Message), redact(item.Detail)
		out.Timeline[i] = item
	}
	out.Occurrences = make([]Occurrence, len(d.Occurrences))
	for i, o := range d.Occurrences {
		o.Summary, o.Error = redact(o.Summary), redact(o.Error)
		o.Details.Source = redact(o.Details.Source)
		logs := make([]LogLine, len(o.Details.Logs))
		for j, l := range o.Details.Logs {
			l.Message, l.Attrs = redact(l.Message), redact(l.Attrs)
			logs[j] = l
		}
		o.Details.Logs = logs
		out.Occurrences[i] = o
	}
	out.Related = make([]Situation, len(d.Related))
	for i, s := range d.Related {
		out.Related[i] = redactSituation(s, redact)
	}
	return out
}

func redactSituation(s Situation, redact func(string) string) Situation {
	s.LastError, s.Summary = redact(s.LastError), redact(s.Summary)
	if s.Category == CategoryServer || s.Category == CategorySources {
		s.Subject, s.Title = redact(s.Subject), redact(s.Title)
	}
	sources := make([]string, len(s.Affected.Sources))
	for i, src := range s.Affected.Sources {
		sources[i] = redact(src)
	}
	s.Affected.Sources = sources
	return s
}

// maxPromptBytes keeps the analysis prompt well inside Ask Ether's limit.
const maxPromptBytes = 24 << 10

// AnalysisPrompt is what "Ask Ether to analyze" sends: the situation, its
// raw errors and its timeline with related log lines. d must already be
// redacted (Redact).
func AnalysisPrompt(d Detail) string {
	s := d.Situation
	var head strings.Builder
	head.WriteString("Analyze this problem on my Ether server. Tell me the most likely cause in plain words and what I should do about it. Use your tools to check the current state if that helps.\n\n")
	fmt.Fprintf(&head, "Problem %s: %s\n", s.Ref, s.Title)
	fmt.Fprintf(&head, "Category: %s · Severity: %s · Status: %s\n", s.Category, s.Severity, s.Status)
	fmt.Fprintf(&head, "Happened %d times, first %s, last %s", s.Count, stamp(s.FirstSeen), stamp(s.LastSeen))
	if s.Recurrences > 0 {
		fmt.Fprintf(&head, ", came back %d times after being resolved", s.Recurrences)
	}
	head.WriteString("\n")
	for _, l := range []struct {
		label string
		list  []string
	}{{"Viewers", s.Affected.Viewers}, {"Titles", s.Affected.Titles}, {"Devices", s.Affected.Devices}, {"Sources", s.Affected.Sources}, {"Nodes", s.Affected.Nodes}} {
		if len(l.list) > 0 {
			fmt.Fprintf(&head, "%s: %s\n", l.label, strings.Join(l.list, ", "))
		}
	}
	if s.Summary != "" {
		fmt.Fprintf(&head, "Latest: %s\n", s.Summary)
	}
	if len(d.Errors) > 0 {
		head.WriteString("\nErrors (newest first):\n")
		for _, e := range d.Errors {
			fmt.Fprintf(&head, "- %s\n", clip(e, 1500))
		}
	}
	if len(d.Fixes) > 0 {
		ids := make([]string, 0, len(d.Fixes))
		for _, f := range d.Fixes {
			ids = append(ids, f.ID)
		}
		fmt.Fprintf(&head, "\nFixes the console already suggests: %s\n", strings.Join(ids, ", "))
	}
	if len(d.Related) > 0 {
		head.WriteString("\nRelated problems:\n")
		for _, r := range d.Related {
			fmt.Fprintf(&head, "- %s %s (%s, %d times)\n", r.Ref, r.Title, r.Status, r.Count)
		}
	}
	lines := make([]string, 0, len(d.Timeline))
	for _, item := range d.Timeline {
		line := stamp(item.At) + " [" + item.Type
		if item.Level != "" {
			line += " " + item.Level
		}
		line += "] " + item.Message
		if item.Viewer != "" || item.Title != "" {
			line += " (" + strings.Trim(item.Viewer+" · "+item.Title, " ·") + ")"
		}
		if item.Repeats > 1 {
			line += fmt.Sprintf(" ×%d", item.Repeats)
		}
		if item.Detail != "" && item.Detail != item.Message {
			line += " — " + clip(item.Detail, 600)
		}
		lines = append(lines, line)
	}
	out := head.String()
	if len(lines) > 0 {
		budget := maxPromptBytes - len(out) - 64
		kept := 0
		size := 0
		for i := len(lines) - 1; i >= 0; i-- {
			if size+len(lines[i])+1 > budget {
				break
			}
			size += len(lines[i]) + 1
			kept++
		}
		lines = lines[len(lines)-kept:]
		out += "\nTimeline (UTC, oldest first):\n" + strings.Join(lines, "\n") + "\n"
	}
	if len(out) > maxPromptBytes {
		out = clip(out, maxPromptBytes)
	}
	return out
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}
