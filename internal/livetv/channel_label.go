package livetv

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// channelLabel is read from the provider's original text, never from an
// automatically shortened name. Zero times mean that the timing is unknown.
type channelLabel struct {
	Clean, Region, Quality                      string
	EventTitle                                  string
	Start, End                                  time.Time
	dated, zoned                                bool // the name itself gives the day, the time zone
	Empty, Radio, Continuous, TimeOnly, Heading bool
}

const maxChannelLabelBytes = 2048

var (
	labelRegion  = regexp.MustCompile(`^(?:\[([A-Z]{2,3})\]|【([A-Z]{2,3})】|\(([A-Z]{2,3})\)|\|([A-Z]{2,3})\||([A-Z]{2,3})\s*(?:[|│•◉●★✪⚽]|::?|\s[-–—]\s|-VIP:))\s*`)
	labelRadio   = regexp.MustCompile(`(?i)(?:^|[\s|•])(?:radio|إذاعة)(?:\s|$)|\d\s*(?:fm|إف إم)(?:\s|$)`)
	labelLoop    = regexp.MustCompile(`(?:^|\D)24\s*[hH]?\s*/\s*(?:7|24)(?:\D|$)`)
	labelTag     = regexp.MustCompile(`(?i)^(?:4K|8K|FHD|UHD|HD|VIP|24\s*h?\s*/\s*(?:7|24))\s*[|│•:–—-]\s*`)
	labelTail    = regexp.MustCompile(`(?:\s+[|│•]?\s*|[|│•])(?:\[([\pL\pN-]+)\]|\(([\pL\pN-]+)\)|([\pL\pN]+))$`)
	labelHeading = regexp.MustCompile(`^(?:#{3,}|[-–—]{3,}|[=*]{3,})\s*[^#*=]+?\s*(?:#{3,}|[-–—]{3,}|[=*]{3,})$`)
)

const labelMarks = " \t◉●★✪⚽☆♦◆➤✦✴️"

func labelBody(raw string) (name, region string) {
	name = strings.Trim(raw, labelMarks)
	for i := 0; i < 8; i++ {
		if m := labelRegion.FindStringSubmatch(name); m != nil {
			code := strings.Join(m[1:], "")
			if isDuplicateRegionCode(strings.ToLower(code)) {
				region = code
				name = strings.Trim(name[len(m[0]):], labelMarks)
				continue
			}
		}
		if m := labelTag.FindString(name); m != "" {
			name = strings.Trim(name[len(m):], labelMarks)
			continue
		}
		break
	}
	return name, region
}

func readChannelLabel(raw string, now time.Time, zone *time.Location) channelLabel {
	l := channelLabel{Clean: raw}
	if len(raw) > maxChannelLabelBytes || !utf8.ValidString(raw) {
		return l
	}
	if isHeadingLabel(raw) {
		l.Heading = true
		return l
	}
	name, region := labelBody(raw)
	l.Region = region
	l.Radio = labelRadio.MatchString(name)
	l.Continuous = labelLoop.MatchString(raw)
	body := name
	for i := 0; ; i++ {
		m := labelTail.FindStringSubmatch(body)
		if m == nil {
			break
		}
		token := strings.ToLower(norm.NFKC.String(m[1] + m[2] + m[3]))
		_, marker, bare := classifyQualityToken(token)
		marker = marker || token == "dvb-t2" || token == "dvb-s2"
		if bare || (!marker && token != "vip") {
			break
		}
		if i == 8 {
			return l
		}
		if marker {
			l.Quality = strings.ToUpper(token)
		}
		body = strings.Trim(body[:len(body)-len(m[0])], labelMarks)
	}
	if l.Quality == "" {
		body = name
	}
	if !l.Radio && !l.Continuous && readEventSlot(&l, name, body, now, zone) && (l.Empty || l.EventTitle != "" || eventRepeat.MatchString(body) || eventClockHint.MatchString(body)) {
		return l
	}
	if body != "" {
		l.Clean = body
	}
	return l
}

func isHeadingLabel(raw string) bool {
	return len(raw) <= maxChannelLabelBytes && labelHeading.MatchString(strings.TrimSpace(raw))
}
