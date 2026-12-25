package catalog

// wordRangeEnd is a bound above every text that begins with prefix, in any order the
// database can have. An ordinary PostgreSQL sorts by the rules of a language, where a
// space or U+FFFF behind a word do not come before and after the letters: 'heist film'
// is not between 'heist ' and 'heist!' there. A higher letter in place of the last one
// is above in each of them. Texts that do not begin with prefix can lie below the bound
// too, so a reader has to look at the beginning itself. "" is no bound.
func wordRangeEnd(prefix string) string {
	for i := len(prefix) - 1; i >= 0; i-- {
		if c := prefix[i]; c >= 'a' && c < 'z' || c >= '0' && c < '9' {
			return prefix[:i] + string(c+1)
		}
	}
	return ""
}
