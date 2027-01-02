package sharefilter_test

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/sharefilter/ratingcases"
)

// Whether the rule is right, not only whether SQL and Go agree on it: the
// expectation is written down in ratingcases, apart from the code it checks.
func TestRatingsOutLeavesOutWhatItShould(t *testing.T) {
	stored := ratingcases.Spelled()
	for _, value := range ratingcases.Values {
		for _, rating := range stored {
			got := sharefilter.RatingsOut(rating, contentrating.EnforceRating(rating), []string{value})
			if want := ratingcases.LeftOut(value, rating); got != want {
				t.Errorf("not %s: %q left out %t, want %t", value, rating, got, want)
			}
		}
	}
}

// What a list lets in has the level of a value in it, or is that value.
func TestRatingsInLetsInNothingElse(t *testing.T) {
	for _, value := range ratingcases.Values {
		for _, rating := range ratingcases.Spelled() {
			if !sharefilter.RatingsIn(rating, contentrating.EnforceRating(rating), []string{value}) {
				continue
			}
			have, want := contentrating.EnforceLevelOf(rating), contentrating.EnforceLevelOf(value)
			same := strings.EqualFold(strings.TrimSpace(rating), value)
			byLevel := strings.Contains(rating, "/") && want != contentrating.Unrated && (have == want || value == "TV-MA" && have == contentrating.Adult)
			none := (value == "NR" || value == "None") && have == contentrating.Unrated
			if !same && !byLevel && !none {
				t.Errorf("only %s: lets %q in", value, rating)
			}
		}
	}
}

func TestRatingsOutByExample(t *testing.T) {
	for _, tc := range []struct {
		not, out, in string
	}{
		{"NC-17", "NC-17|NC17|NC 17|nc_17|us/NC-17|Rated NC-17|Rated NC-17 for violence|X|AO|TV-X|Rated X|Adults Only|XXX|18|18+|+18|19+|de/18|gb/R18|Rated 18|Rx - Hentai|Rx|NC - 17", "R|R - 17+ (violence & profanity)|R+ - Mild Nudity|TV-MA|TVMA|PG-13|G|17|16|de/16|Rated R||NR|Unrated|N/A|?"},
		{"TV-MA", "TV-MA|TVMA|TV_MA|Rated TV-MA|16|17|18|de/16|de/18|NC-17|X|AO", "R|us/R|Rated R|TV-14|PG-13|12|de/12||NR"},
		{"R", "R|r|us/R|R - 17+ (violence & profanity)|R+ - Mild Nudity|Rated R|Rated R for language|Restricted|16|17+|de/16", "NC-17|TV-MA|PG-13|18|de/18|PG|Rated PG for language|"},
		{"PG", "PG|Rated PG|Rated PG for language|6|de/6|gb/PG", "PG-13|Rated PG-13|TV-PG|GP|G|R|12"},
		{"PG-13", "PG-13|PG13|PG 13|PG-13 - Teens 13 or older|12|de/12", "PG|TV-14|R|G|16|PG - Children"},
		{"NR", "NR|Not Rated|Unrated|N/A||?|Exempt from rating|Rated R", "G|R|18|de/18"},
		{"None", "NR||?", "PG"},
		{"18", "18|18+|+18", "16|R|G"},
		{"de/18", "de/18|DE/18", "18|gb/18|R|NC-17"},
	} {
		for _, rating := range strings.Split(tc.out, "|") {
			if !sharefilter.RatingsOut(rating, contentrating.EnforceRating(rating), []string{tc.not}) {
				t.Errorf("not %s: shows %q", tc.not, rating)
			}
		}
		for _, rating := range strings.Split(tc.in, "|") {
			if sharefilter.RatingsOut(rating, contentrating.EnforceRating(rating), []string{tc.not}) {
				t.Errorf("not %s: hides %q", tc.not, rating)
			}
		}
	}
	// A level beside a rating that says nothing counts.
	if !sharefilter.RatingsOut("NR", "NC-17", []string{"NC-17"}) || sharefilter.RatingsOut("", "PG", []string{"NC-17"}) {
		t.Error("the level beside a title without a rating is not read")
	}
}
