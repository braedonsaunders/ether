package problems

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// Causes. Each has rule-based fixes (fixes.go) and console copy.
const (
	// Playback.
	CausePlayFailed       = "play-failed"
	CausePlayAbandoned    = "play-abandoned"
	CauseNoRelease        = "no-release"
	CauseSourceDamaged    = "source-damaged"
	CausePinnedRelease    = "pinned-release"
	CauseVideoConversion  = "video-conversion-off"
	CauseTranscoderFailed = "transcoder-failed"
	CauseStreamLimit      = "stream-limit"
	// Sources.
	CauseIndexerLimit    = "indexer-limit"
	CauseIndexerPaused   = "indexer-paused"
	CauseIndexerOutage   = "indexer-outage"
	CauseProviderOutage  = "provider-outage"
	CauseProviderSignIn  = "provider-sign-in"
	CauseProviderQuota   = "provider-quota"
	CauseDebridThrottled = "debrid-throttled"
	CausePluginSource    = "plugin-source"
	CauseSourceError     = "source-error"
	// Server.
	CauseServerError    = "server-error"
	CauseCrash          = "crash"
	CauseDatabase       = "database-unavailable"
	CauseBackupFailed   = "backup-failed"
	CauseDiskLow        = "disk-low"
	CauseNodeLost       = "node-lost"
	CausePluginJob      = "plugin-job"
	CauseViewerReported = "viewer-report"
	CauseReleaseBlocked = "release-blocked"
)

// sharedCauses take the most recent situation of the same cause when a
// signal cannot name its subject (a player error that only says an indexer
// is out of searches, not which one).
var sharedCauses = map[string]bool{
	CauseIndexerLimit: true, CauseIndexerPaused: true, CauseDebridThrottled: true, CausePinnedRelease: true,
}

var (
	quotedIndexer   = regexp.MustCompile(`(?i)\bindexer "([^"]{1,80})"`)
	quotedPin       = regexp.MustCompile(`(?i)pinned release "([^"]{1,200})"`)
	throttledByName = regexp.MustCompile(`(?i)^(.{1,80}?) asked Ether to slow down`)
)

// PlaybackErrorSignal maps a playback error a player is about to see to the
// source situation behind it. ok is false for errors the viewer can act on
// (or that say nothing about a source), which keep their own text.
func PlaybackErrorSignal(err error) (Signal, bool) {
	if err == nil {
		return Signal{}, false
	}
	raw := err.Error()
	var paused *core.IndexersPausedError
	var throttled *core.DebridThrottleError
	var pin *core.PinnedReleaseError
	switch {
	case errors.As(err, &paused):
		names := cleanNames(paused.Names)
		return indexerPausedSignal(strings.Join(names, ", "), raw), true
	case errors.As(err, &throttled):
		return debridThrottledSignal(throttled.Provider, raw), true
	case errors.As(err, &pin):
		return pinnedReleaseSignal(pin.Release, raw), true
	case errors.Is(err, core.ErrBudgetExhausted):
		return indexerLimitSignal(indexerIn(raw), raw), true
	case errors.Is(err, core.ErrKindCandidatesRejected):
		return noReleaseSignal(raw), true
	}
	return Signal{}, false
}

func cleanNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, name))
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func indexerIn(text string) string {
	if m := quotedIndexer.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

func indexerLimitSignal(indexer, raw string) Signal {
	title := "An indexer hit its limit"
	if indexer != "" {
		title = "Indexer " + indexer + " hit its limit"
	}
	return Signal{
		Category: CategorySources, Cause: CauseIndexerLimit, Subject: indexer, Title: title, Severity: SeverityWarning,
		Summary: "Searches were refused because of a daily or rate limit", Error: raw,
		Details: Details{Source: indexer}, Terms: []string{indexer, "budget", "rate limit"},
	}
}

func indexerPausedSignal(names, raw string) Signal {
	title := "Indexers are paused after timeouts"
	if names != "" {
		title = "Indexer " + names + " is paused after timeouts"
	}
	return Signal{
		Category: CategorySources, Cause: CauseIndexerPaused, Subject: names, Title: title, Severity: SeverityWarning,
		Summary: "No indexer could be searched", Error: raw, Details: Details{Source: names}, Terms: []string{names, "paused"},
	}
}

func debridThrottledSignal(provider, raw string) Signal {
	title := "A debrid service asked Ether to slow down"
	if provider != "" {
		title = provider + " asked Ether to slow down"
	}
	return Signal{
		Category: CategorySources, Cause: CauseDebridThrottled, Subject: provider, Title: title, Severity: SeverityWarning,
		Summary: "The debrid service is throttling requests", Error: raw, Details: Details{Source: provider},
		Terms: []string{provider, "throttl", "slow down"},
	}
}

func pinnedReleaseSignal(release, raw string) Signal {
	return Signal{
		Category: CategoryPlayback, Cause: CausePinnedRelease, Subject: release, Title: "A pinned release couldn't be opened",
		Severity: SeverityWarning, Summary: "The pinned release couldn't be opened", Error: raw,
		Details: Details{Release: release}, Terms: []string{release, "pinned"},
	}
}

func noReleaseSignal(raw string) Signal {
	return Signal{
		Category: CategoryPlayback, Cause: CauseNoRelease, Title: "No release matched", Severity: SeverityWarning,
		Summary: "Releases were found but none matched the title", Error: raw, Terms: []string{"rejected", "no release"},
	}
}

// FailedPlaySignal maps a playback.session.failed event (a play that never
// started or died mid-play) to a situation. ok is false for refusals that
// are policy, not trouble: unreleased titles, parental limits, access.
func FailedPlaySignal(p events.PlaybackSessionFailedPayload, at time.Time, node string) (Signal, bool) {
	title := playTitle(p.PlaybackSessionContext)
	viewer := cmp.Or(strings.TrimSpace(p.Viewer.DisplayName), p.Viewer.Username)
	device := cmp.Or(p.Client.Name, p.Client.Platform)
	app := cmp.Or(p.Client.Product, p.Client.Protocol)
	raw := cmp.Or(strings.TrimSpace(p.Error), p.Reason)
	key, _ := strconv.ParseInt(p.TitleKey, 10, 64)
	sig := Signal{
		At: at, Category: CategoryPlayback, Severity: SeverityWarning, Error: raw,
		ViewerID: p.Viewer.ID, Viewer: viewer, TitleName: title, RatingKey: key, ReleaseID: p.ReleaseID,
		Details: Details{Device: device, App: app, Source: p.Indexer, SessionID: cmp.Or(p.PlayID, p.SessionID), Stage: p.Stage, Node: node},
		Terms:   []string{p.SessionID, p.PlayID, title, p.ReleaseID},
	}
	stage := "never started"
	if p.Stage == "delivery" || p.Stage == "playback" {
		stage = "stopped while playing"
	}
	sig.Summary = fmt.Sprintf("%s %s for %s", cmp.Or(title, "A title"), stage, cmp.Or(viewer, "a viewer"))
	if device != "" {
		sig.Summary += " on " + device
	}
	switch p.ReasonCode {
	case "unreleased", "content_rating", "content_policy", "access_denied", "stream_limit",
		"version_unavailable", "required_audio_missing":
		// The viewer was told why and can act on it; not a problem.
		return Signal{}, false
	case "search_paused":
		return withPlay(indexerPausedSignal("", raw), sig), true
	case "provider_sign_in_failed":
		sig.Category, sig.Cause, sig.Title, sig.Severity = CategorySources, CauseProviderSignIn, "A download provider rejected the server's sign-in", SeverityError
		return sig, true
	case "provider_stream_limit":
		sig.Category, sig.Cause, sig.Title = CategorySources, CauseProviderQuota, "A provider's connection limit turned a play away"
		return sig, true
	case "pinned_release_failed":
		release := ""
		if m := quotedPin.FindStringSubmatch(raw); m != nil {
			release = m[1]
		}
		return withPlay(pinnedReleaseSignal(release, raw), sig), true
	case "video_conversion_off":
		sig.Cause, sig.Subject = CauseVideoConversion, device
		sig.Title = cmp.Or(device, "A device") + " needs video conversion, which is turned off"
		return sig, true
	case "no_release", "release_unavailable":
		return withPlay(noReleaseSignal(raw), sig), true
	case "source_missing", "source_damaged", "unsupported_archive":
		sig.Cause, sig.Subject = CauseSourceDamaged, title
		sig.Title = cmp.Or(title, "A title") + ": the release is damaged or incomplete"
		return sig, true
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "budget exhausted") || strings.Contains(lower, "daily limit") || strings.Contains(lower, "rate limit"):
		return withPlay(indexerLimitSignal(indexerIn(raw), raw), sig), true
	case strings.Contains(lower, "asked ether to slow down"):
		provider := ""
		if m := throttledByName.FindStringSubmatch(raw); m != nil {
			provider = strings.TrimSpace(m[1])
		}
		return withPlay(debridThrottledSignal(provider, raw), sig), true
	case strings.Contains(lower, "releases found but rejected"):
		return withPlay(noReleaseSignal(raw), sig), true
	case strings.Contains(lower, "transcod") || strings.Contains(lower, "ffmpeg") || strings.Contains(lower, "encoder"):
		sig.Cause, sig.Subject = CauseTranscoderFailed, device
		sig.Title = "Transcoder failed on " + cmp.Or(device, "a device")
		sig.Severity = SeverityError
		return sig, true
	}
	sig.Cause, sig.Subject = CausePlayFailed, cmp.Or(p.TitleKey, title)
	if p.Stage == "delivery" || p.Stage == "playback" {
		sig.Title = cmp.Or(title, "A title") + " stopped while playing"
	} else {
		sig.Title = cmp.Or(title, "A title") + " failed to start"
	}
	return sig, true
}

// withPlay puts a play's viewer, title and device on a source signal, so
// the source situation lists who it turned away.
func withPlay(source, play Signal) Signal {
	source.At = play.At
	source.ViewerID, source.Viewer = play.ViewerID, play.Viewer
	source.TitleName, source.RatingKey, source.ReleaseID = play.TitleName, play.RatingKey, play.ReleaseID
	source.Summary = play.Summary
	source.Error = cmp.Or(play.Error, source.Error)
	d := play.Details
	d.Source = cmp.Or(source.Details.Source, d.Source)
	d.Release = cmp.Or(source.Details.Release, d.Release)
	source.Details = d
	source.Terms = append(source.Terms, play.Terms...)
	return source
}

func playTitle(c events.PlaybackSessionContext) string {
	if c.ShowTitle != "" && c.Season > 0 && c.Episode > 0 {
		return fmt.Sprintf("%s S%02dE%02d", c.ShowTitle, c.Season, c.Episode)
	}
	return cmp.Or(c.TitleName, c.ShowTitle)
}

// AbandonedPlay is a play a viewer gave up on before the picture came up.
type AbandonedPlay struct {
	At        time.Time
	ViewerID  int64
	Viewer    string
	Title     string
	RatingKey int64
	Device    string
	App       string
	SessionID string
	Waited    time.Duration
}

// MinAbandonedWait is how long a viewer must have waited before leaving
// for the play to count as a problem rather than a change of mind.
const MinAbandonedWait = 20 * time.Second

// AbandonedPlaySignal reports a viewer who left before the picture came up.
// ok is false for a short wait.
func AbandonedPlaySignal(p AbandonedPlay) (Signal, bool) {
	if p.Waited < MinAbandonedWait {
		return Signal{}, false
	}
	title := cmp.Or(p.Title, "A title")
	viewer := cmp.Or(p.Viewer, "a viewer")
	return Signal{
		At: p.At, Category: CategoryPlayback, Cause: CausePlayAbandoned, Subject: title + " / " + viewer,
		Title:    title + " never started for " + viewer + " (left before picture)",
		Severity: SeverityInfo,
		Summary:  fmt.Sprintf("%s waited %s and left before the picture came up", viewer, p.Waited.Round(time.Second)),
		ViewerID: p.ViewerID, Viewer: p.Viewer, TitleName: p.Title, RatingKey: p.RatingKey,
		Details: Details{Device: p.Device, App: p.App, SessionID: p.SessionID},
		Terms:   []string{p.SessionID, p.Title},
	}, true
}

// EventSignal maps a domain event about a source or the server to a
// situation. recovered is true for events that say a cause cleared; the
// signal then names the situation to resolve.
func EventSignal(ev events.Envelope) (sig Signal, recovered, ok bool) {
	at := ev.OccurredAt
	switch ev.Type {
	case events.EventIndexerBudgetExhausted:
		p, err := events.DecodePayload[events.IndexerBudgetExhaustedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig = indexerLimitSignal(p.IndexerName, "")
		sig.Summary = fmt.Sprintf("Ether's daily %s limit for %s is used up (%d of %d)", p.Metric, cmp.Or(p.IndexerName, "the indexer"), p.Used, p.Limit)
		if p.ResetsAt != nil {
			sig.Summary += "; it resets at " + p.ResetsAt.UTC().Format("15:04 UTC")
		}
	case events.EventIndexerRateLimited:
		p, err := events.DecodePayload[events.IndexerRateLimitedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig = indexerLimitSignal(p.IndexerName, "")
		sig.Summary = fmt.Sprintf("%s refused searches (HTTP %d); Ether waits %s before asking again", cmp.Or(p.IndexerName, "The indexer"), p.StatusCode, (time.Duration(p.RetryAfterMS) * time.Millisecond).Round(time.Second))
	case events.EventIndexerServiceOutage:
		p, err := events.DecodePayload[events.IndexerServiceOutagePayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig = Signal{
			Category: CategorySources, Cause: CauseIndexerOutage, Subject: p.IndexerName, Title: "Indexer " + p.IndexerName + " is down",
			Severity: SeverityError, Summary: fmt.Sprintf("%d requests in a row failed", p.ConsecutiveFailures), Error: p.Error,
			Details: Details{Source: p.IndexerName}, Terms: []string{p.IndexerName},
		}
	case events.EventIndexerServiceRecovered:
		p, err := events.DecodePayload[events.IndexerServiceRecoveredPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig, recovered = Signal{Category: CategorySources, Cause: CauseIndexerOutage, Subject: p.IndexerName}, true
	case events.EventProviderServiceOutage:
		p, err := events.DecodePayload[events.ProviderServiceOutagePayload](ev)
		if err != nil {
			return sig, false, false
		}
		name := cmp.Or(p.ProviderName, p.ProviderID)
		sig = Signal{
			Category: CategorySources, Cause: CauseProviderOutage, Subject: name, Title: name + " is unavailable",
			Severity: SeverityError, Summary: fmt.Sprintf("Ether backs off for %ds before trying again", p.BackoffSec), Error: p.Error,
			Details: Details{Source: name, App: p.Kind}, Terms: []string{name, p.ProviderID},
		}
	case events.EventProviderServiceRecovered:
		p, err := events.DecodePayload[events.ProviderServiceRecoveredPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig, recovered = Signal{Category: CategorySources, Cause: CauseProviderOutage, Subject: cmp.Or(p.ProviderName, p.ProviderID)}, true
	case events.EventProviderAuthRejected:
		p, err := events.DecodePayload[events.ProviderAuthRejectedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		name := cmp.Or(p.ProviderName, p.ProviderID)
		sig = Signal{
			Category: CategorySources, Cause: CauseProviderSignIn, Subject: name, Title: name + " rejected the server's sign-in",
			Severity: SeverityError, Summary: "The provider refused Ether's credentials", Error: p.Error,
			Details: Details{Source: name}, Terms: []string{name},
		}
	case events.EventProviderQuotaExhausted:
		p, err := events.DecodePayload[events.ProviderQuotaExhaustedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		name := cmp.Or(p.ProviderName, p.ProviderID)
		sig = Signal{
			Category: CategorySources, Cause: CauseProviderQuota, Subject: name, Title: name + " reached its limit",
			Severity: SeverityWarning, Summary: fmt.Sprintf("%s: %d of %d used", p.Metric, p.Used, p.Limit),
			Details: Details{Source: name}, Terms: []string{name},
		}
	case events.EventPluginHealthDegraded:
		p, err := events.DecodePayload[events.PluginHealthDegradedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		name := cmp.Or(p.Name, p.PluginID)
		sig = Signal{
			Category: CategorySources, Cause: CausePluginSource, Subject: cmp.Or(p.PluginID, name), Title: "Plugin " + name + " is failing",
			Severity: SeverityWarning, Summary: fmt.Sprintf("%d failures in a row", p.ConsecutiveFailures), Error: p.LastError,
			Details: Details{Source: name}, Terms: []string{name, p.PluginID},
		}
	case events.EventPluginHealthRecovered:
		p, err := events.DecodePayload[events.PluginHealthRecoveredPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig, recovered = Signal{Category: CategorySources, Cause: CausePluginSource, Subject: cmp.Or(p.PluginID, p.Name)}, true
	case events.EventPluginJobFailed:
		p, err := events.DecodePayload[events.PluginJobFailedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		name := cmp.Or(p.Name, p.PluginID)
		sig = Signal{
			Category: CategoryServer, Cause: CausePluginJob, Subject: cmp.Or(p.PluginID, name) + " " + p.Job, Title: "Plugin " + name + ": " + cmp.Or(p.Job, "a job") + " failed",
			Severity: SeverityWarning, Summary: "A plugin's " + cmp.Or(p.Kind, "background") + " job failed", Error: p.Error,
			Details: Details{Source: name}, Terms: []string{name, p.PluginID, p.Job},
		}
	case events.EventSystemBackupFailed:
		p, err := events.DecodePayload[events.SystemBackupFailedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig = Signal{
			Category: CategoryServer, Cause: CauseBackupFailed, Title: "Backup failed", Severity: SeverityError,
			Summary: fmt.Sprintf("A %s backup failed (%d in a row)", cmp.Or(p.Kind, "scheduled"), p.ConsecutiveFailures), Error: p.Error,
			Terms: []string{"backup"},
		}
	case events.EventSystemBackupCompleted:
		sig, recovered = Signal{Category: CategoryServer, Cause: CauseBackupFailed}, true
	case events.EventSystemServerCrashed:
		p, err := events.DecodePayload[events.SystemServerCrashedPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig = Signal{
			Category: CategoryServer, Cause: CauseCrash, Title: "Ether crashed and restarted", Severity: SeverityCritical,
			Summary: "Ether " + p.Version + " stopped unexpectedly", Error: p.ExitReason, Terms: []string{"panic", "crash"},
		}
	case events.EventClusterDatabaseUnavailable:
		p, err := events.DecodePayload[events.ClusterDatabaseUnavailablePayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig = Signal{
			Category: CategoryServer, Cause: CauseDatabase, Title: "The database is unreachable", Severity: SeverityCritical,
			Summary: "Ether could not reach its " + cmp.Or(p.Dialect, "") + " database", Error: p.Error, Terms: []string{"database", "postgres"},
		}
	case events.EventClusterDatabaseRecovered:
		sig, recovered = Signal{Category: CategoryServer, Cause: CauseDatabase}, true
	case events.EventSystemDiskLow:
		p, err := events.DecodePayload[events.SystemDiskLowPayload](ev)
		if err != nil {
			return sig, false, false
		}
		sig = Signal{
			Category: CategoryServer, Cause: CauseDiskLow, Subject: p.Volume, Title: "Disk space is low on " + cmp.Or(p.Volume, "a volume"),
			Severity: SeverityWarning, Summary: fmt.Sprintf("%d MB free of %d MB", p.FreeBytes>>20, p.TotalBytes>>20), Terms: []string{"disk", "space"},
		}
	case events.EventClusterNodeLost:
		p, err := events.DecodePayload[events.ClusterNodeLostPayload](ev)
		if err != nil {
			return sig, false, false
		}
		name := cmp.Or(p.NodeName, p.NodeID)
		sig = Signal{
			Category: CategoryServer, Cause: CauseNodeLost, Subject: name, Title: "Cluster node " + name + " stopped responding",
			Severity: SeverityError, Summary: fmt.Sprintf("%d members left", p.MemberCount), Details: Details{Node: name}, Terms: []string{name, p.NodeID},
		}
	default:
		return sig, false, false
	}
	sig.At = at
	sig.Details.Node = cmp.Or(sig.Details.Node, ev.Node)
	return sig, recovered, true
}

// ReportSignal is a viewer's report of a bad release.
func ReportSignal(at time.Time, viewerID int64, viewer, releaseID, releaseName, title string, ratingKey int64, reason, note string) Signal {
	sig := Signal{
		At: at, Category: CategoryReports, Cause: CauseViewerReported, Subject: releaseID,
		Title:    "Viewers reported " + cmp.Or(title, "a title"),
		Severity: SeverityWarning,
		Summary:  cmp.Or(viewer, "A viewer") + " reported it: " + reason,
		ViewerID: viewerID, Viewer: viewer, TitleName: title, RatingKey: ratingKey, ReleaseID: releaseID,
		Details: Details{Release: releaseName}, Terms: []string{releaseID, title},
	}
	if note != "" {
		sig.Summary += " “" + note + "”"
	}
	return sig
}

// BlockedReleaseSignal records the owner's Bad release button: the release
// is blocked, so the situation is a resolved record kept with the viewers'
// reports.
func BlockedReleaseSignal(at time.Time, releaseID, releaseName, title string, ratingKey int64, reason string, switched, kept int) Signal {
	sig := Signal{
		At:        at,
		Category:  CategoryReports,
		Cause:     CauseReleaseBlocked,
		Subject:   releaseID,
		Title:     "Bad release blocked: " + cmp.Or(title, releaseName, "a release"),
		Severity:  SeverityInfo,
		Summary:   "Blocked from the console",
		TitleName: title,
		RatingKey: ratingKey,
		ReleaseID: releaseID,
		Details:   Details{Release: releaseName},
		Terms:     []string{releaseID, title},
	}
	if reason != "" {
		sig.Summary += ": " + reason
	}
	if switched > 0 {
		sig.Summary += fmt.Sprintf(" · %d stream(s) switched to another version", switched)
	}
	if kept > 0 {
		sig.Summary += fmt.Sprintf(" · %d stream(s) kept playing", kept)
	}
	return sig
}

var (
	logNumbers = regexp.MustCompile(`(?:0x)?[0-9a-fA-F]*[0-9][0-9a-fA-F]*`)
	logQuoted  = regexp.MustCompile(`"[^"]*"|'[^']*'`)
)

// logAreas names server areas; the first whose words appear wins.
var logAreas = []struct{ area, label string }{
	{"database", "Database"}, {"cluster", "Cluster"}, {"transcoder", "Transcoder"}, {"backups", "Backups"},
	{"crash", "Crashes and restarts"}, {"plugins", "Plugins"}, {"usenet", "Usenet"}, {"indexers", "Indexers"},
	{"debrid", "Debrid"},
}

var logAreaWords = map[string][]string{
	"database":   {"database", "sqlite", "postgres", "sql:", "migrat"},
	"cluster":    {"cluster", "leader", "heartbeat"},
	"transcoder": {"transcod", "ffmpeg", "encoder", "hwaccel", "vaapi", "nvenc"},
	"backups":    {"backup", "restore"},
	"crash":      {"panic", "crash", "restart"},
	"plugins":    {"plugin"},
	"usenet":     {"usenet", "nntp"},
	"indexers":   {"indexer", "newznab", "torznab"},
	"debrid":     {"debrid"},
}

// LogArea names the server area a log record is about, and its label.
func LogArea(rec LogRecord) (area, label string) {
	text := strings.ToLower(rec.Component + " " + rec.Message + " " + rec.Attrs)
	for _, a := range logAreas {
		for _, w := range logAreaWords[a.area] {
			if strings.Contains(text, w) {
				return a.area, a.label
			}
		}
	}
	if c := strings.TrimSpace(rec.Component); c != "" {
		return strings.ToLower(c), strings.ToUpper(c[:1]) + c[1:]
	}
	return "server", "Server"
}

// logFingerprint folds the parts of a message that change between repeats
// (numbers, ids, quoted values) so repeats key one situation.
func logFingerprint(message string) string {
	s := logQuoted.ReplaceAllString(message, `"…"`)
	s = logNumbers.ReplaceAllString(s, "#")
	return clip(NormalizeSubject(s), 120)
}

// ServerErrorSignal maps an error-level log record to a server situation.
// ok is false for records about one play (the playback detectors cover
// those) and for the engine's own records.
func ServerErrorSignal(rec LogRecord) (Signal, bool) {
	if rec.Session != "" || strings.EqualFold(rec.Component, "problems") || strings.TrimSpace(rec.Message) == "" {
		return Signal{}, false
	}
	area, label := LogArea(rec)
	sig := Signal{
		At: rec.At, Category: CategoryServer, Cause: CauseServerError, Subject: area + ": " + logFingerprint(rec.Message),
		Title: label + ": " + clip(rec.Message, 120), Severity: SeverityError,
		Summary: clip(rec.Message, maxText), Error: strings.TrimSpace(rec.Message + " " + rec.Attrs),
		Details: Details{Source: label, Logs: []LogLine{{At: rec.At, Level: "error", Message: clip(rec.Message, maxText), Attrs: rec.Attrs}}},
	}
	switch area {
	case "database", "crash":
		sig.Severity = SeverityCritical
	case "usenet", "indexers", "debrid":
		sig.Category, sig.Cause = CategorySources, CauseSourceError
	}
	return sig, true
}
