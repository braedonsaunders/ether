package catalog

// wordRangeEnd is a bound above every text that begins with prefix, in byte order and in
// the order of English, German, French and Swedish. An ordinary PostgreSQL sorts by the
// rules of a language, where a space or U+FFFF behind a word do not come before and after
// the letters: 'heist film' is not between 'heist ' and 'heist!' there. A higher letter
// in place of the last one is above in both. Where a language sorts a pair of letters as
// one (Czech 'ch', Danish 'aa') or z elsewhere (Estonian), some words still lie outside.
// Without a letter a to y or a digit 0 to 8 the bound is U+FFFF behind the word, which
// holds in byte order alone. Texts that do not begin with prefix can lie below the bound
// too, so a reader has to look at the beginning itself.
func wordRangeEnd(prefix string) string {
	for i := len(prefix) - 1; i >= 0; i-- {
		if c := prefix[i]; c >= 'a' && c < 'z' || c >= '0' && c < '9' {
			return prefix[:i] + string(c+1)
		}
	}
	return prefix + "\uffff"
}
