package releaseparse

import (
	"strings"
	"unicode"
)

var streamingServices = map[string]bool{
	"ALL4": true, "IP": true, "ITVX": true, "MY5": true,
	"DSNP": true, "AMZN": true, "ATVP": true, "NF": true, "HMAX": true, "MAX": true,
	"PCOK": true, "HULU": true, "STAN": true, "CRAV": true, "APTV": true, "APTV+": true,
	"CR": true, "PMTP": true, "PPLUS": true, "SHO": true, "RKTN": true, "VIKI": true,
}

func HasStreamingServiceTag(name, group string) bool {
	tokens := strings.FieldsFunc(strings.ToUpper(name), func(char rune) bool {
		return char != '+' && !unicode.IsLetter(char) && !unicode.IsDigit(char)
	})
	afterResolution := false
	for index, token := range tokens {
		if streamingServices[token] {
			last := index == len(tokens)-1 || (index == len(tokens)-2 && containers[strings.ToLower(tokens[index+1])])
			if last && strings.EqualFold(token, group) {
				continue
			}
			beforeWeb := index+1 < len(tokens) && (tokens[index+1] == "WEB" || tokens[index+1] == "WEBDL")
			if afterResolution || beforeWeb {
				return true
			}
		}
		switch token {
		case "360P", "480P", "540P", "576P", "720P", "1080I", "1080P", "1440P", "2160P", "4320P":
			afterResolution = true
		}
	}
	return false
}

// Shops and services whose short names are ordinary words or language tags
// elsewhere. They count only right before the web source.
var homeServices = map[string]bool{
	"IT": true, "MA": true, "HBO": true, "ROKU": true, "TUBI": true, "VUDU": true, "FAH": true, "PLAY": true,
	"JHS": true, "JIOHOTSTAR": true, "HOTSTAR": true, "DSNPHS": true, "HS": true, "JC": true, "SUNNXT": true, "SNXT": true,
	"SONYLIV": true, "SONY": true, "SLIV": true, "ZEE5": true, "AHA": true, "MMAX": true, "MANORAMAMAX": true, "SAINAPLAY": true,
	"LGP": true, "LIONSGATEPLAY": true, "ETVWIN": true, "MUBI": true, "SHUDDER": true, "AMC+": true, "AMCP": true, "CC": true,
	"PEACOCK": true, "PARAMOUNT+": true, "DISCOVERY+": true, "DSCP": true, "NOW": true, "SKST": true, "VIAPLAY": true, "FRIDAY": true,
	"MGM+": true, "MGMP": true, "STARZ": true, "STZ": true, "BCORE": true, "KNPY": true, "HOOPLA": true, "PLEX": true, "WAVVE": true, "TVING": true, "UNEXT": true,
}

// NamesHomeService reports a name that says from which streaming service or shop
// the copy was taken.
func NamesHomeService(name, group string) bool {
	if HasStreamingServiceTag(name, group) {
		return true
	}
	tokens := strings.FieldsFunc(strings.ToUpper(name), func(char rune) bool {
		return char != '+' && !unicode.IsLetter(char) && !unicode.IsDigit(char)
	})
	for i, token := range tokens[:max(0, len(tokens)-1)] {
		if next := tokens[i+1]; i > 0 && homeServices[token] && (next == "WEB" || next == "WEBDL" || next == "WEBRIP") {
			return true
		}
	}
	return false
}
