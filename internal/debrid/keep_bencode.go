package debrid

import "bytes"

// keepCanonicalTorrent reports whether data is exactly one bencoded
// dictionary in canonical form: dictionary keys are strings in strictly
// ascending byte order (so no key repeats), integers and string lengths
// have no leading zeros and no "-0", and nothing follows the dictionary's
// end. Such a file has one info value, so its info hash is the content
// any reader of the file sees. Re-encoding it gives the same bytes.
func keepCanonicalTorrent(data []byte) bool {
	if len(data) == 0 || data[0] != 'd' {
		return false
	}
	end, ok := canonicalValue(data, 0, 0)
	return ok && end == len(data)
}

// canonicalValue checks the canonical value at data[i:] and returns the
// index just past it.
func canonicalValue(data []byte, i, depth int) (int, bool) {
	if i >= len(data) || depth > 64 {
		return 0, false
	}
	switch c := data[i]; {
	case c == 'i':
		j := i + 1
		if j < len(data) && data[j] == '-' {
			j++
			if j < len(data) && data[j] == '0' {
				return 0, false // "-0" or a negative with a leading zero
			}
		}
		end, ok := canonicalDigits(data, j, 'e')
		return end + 1, ok
	case c >= '0' && c <= '9':
		end, ok := canonicalDigits(data, i, ':')
		if !ok {
			return 0, false
		}
		n := 0
		for _, d := range data[i:end] {
			if n > len(data) {
				return 0, false
			}
			n = n*10 + int(d-'0')
		}
		if n > len(data)-end-1 {
			return 0, false
		}
		return end + 1 + n, true
	case c == 'l':
		i++
		for i < len(data) && data[i] != 'e' {
			var ok bool
			if i, ok = canonicalValue(data, i, depth+1); !ok {
				return 0, false
			}
		}
		return i + 1, i < len(data)
	case c == 'd':
		i++
		var prev []byte
		for first := true; i < len(data) && data[i] != 'e'; first = false {
			if data[i] < '0' || data[i] > '9' {
				return 0, false // keys are strings
			}
			end, ok := canonicalValue(data, i, depth+1)
			if !ok {
				return 0, false
			}
			key := data[bytes.IndexByte(data[i:end], ':')+i+1 : end]
			if !first && bytes.Compare(prev, key) >= 0 {
				return 0, false
			}
			prev = key
			if i, ok = canonicalValue(data, end, depth+1); !ok {
				return 0, false
			}
		}
		return i + 1, i < len(data)
	}
	return 0, false
}

// canonicalDigits checks a run of decimal digits from i up to stop (one
// digit at least, no leading zero) and returns the index of stop.
func canonicalDigits(data []byte, i int, stop byte) (int, bool) {
	j := i
	for j < len(data) && data[j] >= '0' && data[j] <= '9' {
		j++
	}
	if j == i || j >= len(data) || data[j] != stop || data[i] == '0' && j-i > 1 {
		return 0, false
	}
	return j, true
}
