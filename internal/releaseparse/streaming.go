package releaseparse

import (
	"strings"
	"unicode"
)

// streamingServices are the streaming-service tags WEB releases carry
// ("Show.S01E01.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP"), upper case. They are
// release tags, never episode title words (splitEpisodeTail).
var streamingServices = map[string]bool{
	"ALL4": true, "IP": true, "ITVX": true, "MY5": true,
	"DSNP": true, "AMZN": true, "ATVP": true, "NF": true, "HMAX": true, "MAX": true,
	"PCOK": true, "HULU": true, "STAN": true, "CRAV": true, "APTV": true, "APTV+": true,
	"CR": true, "PMTP": true, "PPLUS": true, "SHO": true, "RKTN": true, "VIKI": true,
}

// IsStreamingServiceTag reports whether an upper-case token is a
// streaming-service tag.
func IsStreamingServiceTag(token string) bool { return streamingServices[token] }

// StreamingService returns the streaming-service tag a release name
// carries ("AMZN"), or "". Short tags are also ordinary words ("Mad Max",
// "Stan"), so a tag counts only in the release's technical tail: after a
// resolution, or directly before the WEB source ("NF.WEB-DL"). group is the
// parsed release group: a group named like a service is not one.
func StreamingService(name, group string) string {
	tokens := strings.FieldsFunc(name, func(r rune) bool {
		return r != '+' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	afterResolution := false
	for i, tok := range tokens {
		u := strings.ToUpper(tok)
		if streamingServices[u] {
			last := i == len(tokens)-1 || (i == len(tokens)-2 && containers[strings.ToLower(tokens[i+1])])
			if last && strings.EqualFold(tok, group) {
				continue
			}
			if afterResolution || (i+1 < len(tokens) && strings.HasPrefix(strings.ToUpper(tokens[i+1]), "WEB")) {
				return u
			}
		}
		if isResolutionToken(u) {
			afterResolution = true
		}
	}
	return ""
}

// isResolutionToken matches "1080P", "720P", "1080I", "2160P".
func isResolutionToken(u string) bool {
	if len(u) < 4 || len(u) > 5 {
		return false
	}
	if last := u[len(u)-1]; last != 'P' && last != 'I' {
		return false
	}
	return strings.Trim(u[:len(u)-1], "0123456789") == ""
}
