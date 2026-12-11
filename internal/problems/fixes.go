package problems

import (
	"net/url"
	"strings"
)

// Fix is one recommended step. The console words it from ID; Href deep
// links to where the owner makes the change.
type Fix struct {
	ID   string `json:"id"`
	Href string `json:"href,omitempty"`
}

// Fixes recommends what to do about a situation, most likely first.
func Fixes(s Situation) []Fix {
	switch s.Cause {
	case CauseIndexerLimit:
		return []Fix{{ID: "raise-indexer-limit", Href: "/sources/indexers"}, {ID: "add-indexer", Href: "/sources/indexers"}}
	case CauseIndexerPaused, CauseIndexerOutage:
		return []Fix{{ID: "check-indexer", Href: "/sources/indexers"}, {ID: "wait-recovers"}}
	case CauseProviderOutage:
		return []Fix{{ID: "check-provider", Href: providerHref(s)}, {ID: "wait-recovers"}}
	case CauseProviderSignIn:
		return []Fix{{ID: "provider-sign-in", Href: providerHref(s)}}
	case CauseProviderQuota:
		return []Fix{{ID: "provider-quota", Href: providerHref(s)}}
	case CauseDebridThrottled:
		return []Fix{{ID: "debrid-wait", Href: "/sources/debrid"}, {ID: "debrid-account", Href: "/sources/debrid"}}
	case CausePluginSource, CausePluginJob:
		return []Fix{{ID: "check-plugin", Href: "/plugins"}}
	case CauseSourceError:
		return []Fix{{ID: "check-sources", Href: "/sources"}, {ID: "open-logs", Href: "/maintenance/logs"}}
	case CauseNoRelease:
		return []Fix{{ID: "check-quality-profile", Href: "/releases/profiles"}, {ID: "search-releases", Href: "/releases/searching"}, {ID: "check-indexer", Href: "/sources/indexers"}}
	case CauseSourceDamaged, CausePinnedRelease:
		return []Fix{{ID: "block-release"}, {ID: "check-blocklist", Href: "/releases/blocklist"}}
	case CauseVideoConversion, CauseTranscoderFailed:
		return []Fix{{ID: "check-playback", Href: "/playback"}, {ID: "check-hardware", Href: "/playback"}}
	case CauseStreamLimit:
		return []Fix{{ID: "raise-stream-limit", Href: "/playback"}}
	case CausePlayAbandoned:
		return []Fix{{ID: "check-start-times", Href: "/activity/experience"}, {ID: "open-history", Href: "/activity/history"}}
	case CausePlayFailed:
		return []Fix{{ID: "open-history", Href: "/activity/history"}, {ID: "try-another-version"}}
	case CauseViewerReported:
		return []Fix{{ID: "block-release"}, {ID: "dismiss-report"}}
	case CauseReleaseBlocked:
		return []Fix{{ID: "check-blocklist", Href: "/releases/blocklist"}}
	case CauseBackupFailed:
		return []Fix{{ID: "check-backups", Href: "/maintenance/backups"}}
	case CauseDiskLow:
		return []Fix{{ID: "free-disk", Href: "/cache"}}
	case CauseDatabase:
		return []Fix{{ID: "check-database", Href: "/cluster"}, {ID: "open-logs", Href: "/maintenance/logs"}}
	case CauseNodeLost:
		return []Fix{{ID: "check-cluster", Href: "/cluster"}}
	case CauseCrash:
		return []Fix{{ID: "open-logs", Href: "/maintenance/logs"}, {ID: "record-problem", Href: "/maintenance/troubleshooting"}}
	case CauseServerError:
		return serverErrorFixes(s)
	}
	return []Fix{{ID: "open-logs", Href: "/maintenance/logs"}}
}

func providerHref(s Situation) string {
	text := strings.ToLower(s.Subject + " " + strings.Join(s.Affected.Sources, " "))
	for _, d := range []string{"debrid", "torbox", "premiumize", "offcloud"} {
		if strings.Contains(text, d) {
			return "/sources/debrid"
		}
	}
	return "/sources/usenet"
}

func serverErrorFixes(s Situation) []Fix {
	area, _, _ := strings.Cut(s.Subject, ":")
	logs := Fix{ID: "open-logs", Href: "/maintenance/logs?q=" + url.QueryEscape(area)}
	switch area {
	case "database":
		return []Fix{{ID: "check-database", Href: "/cluster"}, logs}
	case "cluster":
		return []Fix{{ID: "check-cluster", Href: "/cluster"}, logs}
	case "transcoder":
		return []Fix{{ID: "check-hardware", Href: "/playback"}, logs}
	case "backups":
		return []Fix{{ID: "check-backups", Href: "/maintenance/backups"}, logs}
	case "plugins":
		return []Fix{{ID: "check-plugin", Href: "/plugins"}, logs}
	case "crash":
		return []Fix{logs, {ID: "record-problem", Href: "/maintenance/troubleshooting"}}
	}
	return []Fix{logs}
}
