package collections

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
)

// Home quality lists are single-kind templates for Home rows. A row hides
// what a viewer has watched and refills from the whole collection, so each
// one holds a deep pool behind its rating and vote floor. Discover-backed
// sources (tmdbDiscover, watchProvider) get the floors and date windows in
// the TMDB query, so the pool fills to its size; chart sources (tmdbList,
// MDBList) are filtered after the fetch and keep what passes.
const (
	// Trending: TMDB's weekly chart (at most 100 titles), floored after the
	// fetch. New releases trend before many have voted, so the floor is low
	// enough to keep this week's big films and drops one-off curiosities.
	homeTrendFilmRating, homeTrendFilmVotes = 6.0, 200
	// Series trend on smaller audiences than films; 100 votes still drops
	// shows almost nobody has rated.
	homeTrendSeriesRating, homeTrendSeriesVotes = 6.5, 100
	// Trending rows show the top of a 100-title chart.
	homeTrendPool = 60

	// Popular now: TMDB discover by popularity, well liked by a real audience.
	homePopularRating                            = 6.5
	homePopularFilmVotes, homePopularSeriesVotes = 500, 300
	homePopularPool                              = 200

	// New films: released in the last three months.
	homeNewFilmWindow                   = "90d"
	homeNewFilmRating, homeNewFilmVotes = 6.3, 150
	// New series: first aired in the last six months; series gather votes
	// slowly, so the vote floor is lower and the rating floor higher.
	homeNewSeriesWindow                     = "180d"
	homeNewSeriesRating, homeNewSeriesVotes = 6.8, 80
	homeNewPool                             = 100

	// Best of the last 12 months: a rolling window, so no yearly edit.
	homeBestWindow                            = "365d"
	homeBestFilmRating, homeBestFilmVotes     = 7.2, 400
	homeBestSeriesRating, homeBestSeriesVotes = 7.6, 200
	homeBestPool                              = 100

	// Acclaimed: the stock acclaimed templates read only the catalogue
	// mirror, cap at 100 and sort by rating (the same ten on top forever);
	// these ask TMDB discover for every match and order by popularity.
	homeAcclaimedRating                              = 7.8
	homeAcclaimedFilmVotes, homeAcclaimedSeriesVotes = 3000, 1000
	homeAcclaimedPool                                = 300

	// Netflix and HBO Max, in the server's region.
	homeStreamingRating, homeStreamingVotes = 6.5, 300
	homeStreamingPool                       = 200

	// Most popular films of any year: the deep pool behind "100 I have not
	// seen".
	homeDeepRating, homeDeepVotes = 6.5, 1000
	homeDeepPool                  = 300

	// Trakt's trending charts, mirrored on MDBList (250 titles each, public,
	// no key). Floored like TMDB's trending charts.
	homeTraktPool          = 150
	homeTraktFilmsListURL  = "https://mdblist.com/lists/snoak/trending-movies/json"
	homeTraktSeriesListURL = "https://mdblist.com/lists/snoak/trakt-s-trending-shows/json"
)

// homeNotTVGenres are TMDB's TV genre ids for Talk, News, Reality and Soap,
// left out of series discover queries so the pool stays deep (the notTV
// exclude enforces the same after the fetch, for every source).
const homeNotTVGenres = "10767,10763,10764,10766"

func homeFloor(rating float64, votes int) []core.CollectionRule {
	return []core.CollectionRule{mkRule("rating", "gte", rating), mkRule("votes", "gte", votes)}
}

func homeDiscover(media, sortBy string) []core.CollectionSource {
	params := map[string]string{"sort_by": sortBy}
	if media == MediaShow {
		params["without_genres"] = homeNotTVGenres
	}
	return []core.CollectionSource{{Kind: "tmdbDiscover", Params: params}}
}

// homeTpl is a floored, single-kind Home list. Series lists leave out talk,
// news, reality and soap.
func homeTpl(name, media string, sources []core.CollectionSource, rules []core.CollectionRule, fns ...func(*core.CollectionSpec)) core.CollectionSpec {
	sp := with(tpl(name, media, sources, rules...), fns...)
	if media == MediaShow {
		sp.Exclude = append(sp.Exclude, notTV)
	}
	return sp
}

func trendingChart(media string) []core.CollectionSource {
	return []core.CollectionSource{{Kind: "tmdbList", List: "trending_week", MediaType: media}}
}

var homeTemplateDefs = []templateDef{
	{"home-trending-films", extend.T("Trending Films").Source, extend.T("This week's trending films on TMDB, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trending Films").Source, MediaMovie, trendingChart(MediaMovie), homeFloor(homeTrendFilmRating, homeTrendFilmVotes),
			sortBy("source", false), limit(homeTrendPool))},
	{"home-trending-series", extend.T("Trending Series").Source, extend.T("This week's trending series on TMDB, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trending Series").Source, MediaShow, trendingChart(MediaShow), homeFloor(homeTrendSeriesRating, homeTrendSeriesVotes),
			sortBy("source", false), limit(homeTrendPool))},
	{"home-popular-films", extend.T("Popular Films").Source, extend.T("The most popular well-rated films on TMDB right now.").Source, catTop,
		homeTpl(extend.T("Popular Films").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"), homeFloor(homePopularRating, homePopularFilmVotes),
			limit(homePopularPool))},
	{"home-popular-series", extend.T("Popular Series").Source, extend.T("The most popular well-rated series on TMDB right now.").Source, catTop,
		homeTpl(extend.T("Popular Series").Source, MediaShow, homeDiscover(MediaShow, "popularity.desc"), homeFloor(homePopularRating, homePopularSeriesVotes),
			limit(homePopularPool))},
	{"home-new-films", extend.T("New Films").Source, extend.T("Well-rated films released in the last three months, most popular first.").Source, catNew,
		homeTpl(extend.T("New Films").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"),
			append(homeFloor(homeNewFilmRating, homeNewFilmVotes), mkRule("released", "within", homeNewFilmWindow)), limit(homeNewPool))},
	{"home-new-series", extend.T("Series Premieres").Source, extend.T("Well-rated series that premiered in the last six months, most popular first.").Source, catNew,
		homeTpl(extend.T("Series Premieres").Source, MediaShow, homeDiscover(MediaShow, "popularity.desc"),
			append(homeFloor(homeNewSeriesRating, homeNewSeriesVotes), mkRule("released", "within", homeNewSeriesWindow)), limit(homeNewPool))},
	{"home-best-films-12m", extend.T("Best Films of the Last 12 Months").Source, extend.T("The best-rated films released in the past year; the window moves with the calendar.").Source, catAcclaimed,
		homeTpl(extend.T("Best Films of the Last 12 Months").Source, MediaMovie, homeDiscover(MediaMovie, "vote_average.desc"),
			append(homeFloor(homeBestFilmRating, homeBestFilmVotes), mkRule("released", "within", homeBestWindow)), sortBy("rating", true), limit(homeBestPool), refresh(RefreshWeekly))},
	{"home-best-series-12m", extend.T("Best Series of the Last 12 Months").Source, extend.T("The best-rated series that premiered in the past year; the window moves with the calendar.").Source, catAcclaimed,
		homeTpl(extend.T("Best Series of the Last 12 Months").Source, MediaShow, homeDiscover(MediaShow, "vote_average.desc"),
			append(homeFloor(homeBestSeriesRating, homeBestSeriesVotes), mkRule("released", "within", homeBestWindow)), sortBy("rating", true), limit(homeBestPool), refresh(RefreshWeekly))},
	{"home-acclaimed-films", extend.T("Acclaimed Films").Source, extend.T("Films rated highly by thousands of viewers, most popular first.").Source, catAcclaimed,
		homeTpl(extend.T("Acclaimed Films").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"), homeFloor(homeAcclaimedRating, homeAcclaimedFilmVotes),
			limit(homeAcclaimedPool), refresh(RefreshWeekly))},
	{"home-acclaimed-series", extend.T("Highly Rated Series").Source, extend.T("Series rated highly by a large audience, most popular first.").Source, catAcclaimed,
		homeTpl(extend.T("Highly Rated Series").Source, MediaShow, homeDiscover(MediaShow, "popularity.desc"), homeFloor(homeAcclaimedRating, homeAcclaimedSeriesVotes),
			limit(homeAcclaimedPool), refresh(RefreshWeekly))},
	{"home-netflix-films", extend.T("Netflix Films").Source, extend.T("Popular, well-rated films streaming on Netflix in your region.").Source, catStreaming,
		homeTpl(extend.T("Netflix Films").Source, MediaMovie, srcs(provider(8, "Netflix")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#e50914"))},
	{"home-netflix-series", extend.T("Netflix Series").Source, extend.T("Popular, well-rated series streaming on Netflix in your region.").Source, catStreaming,
		homeTpl(extend.T("Netflix Series").Source, MediaShow, srcs(provider(8, "Netflix")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#e50914"))},
	{"home-hbo-max-films", extend.T("HBO Max Films").Source, extend.T("Popular, well-rated films streaming on HBO Max in your region.").Source, catStreaming,
		homeTpl(extend.T("HBO Max Films").Source, MediaMovie, srcs(provider(1899, "HBO Max")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#002be7"))},
	{"home-hbo-max-series", extend.T("HBO Max Series").Source, extend.T("Popular, well-rated series streaming on HBO Max in your region.").Source, catStreaming,
		homeTpl(extend.T("HBO Max Series").Source, MediaShow, srcs(provider(1899, "HBO Max")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#002be7"))},
	{"home-most-popular-films", extend.T("Most Popular Films").Source, extend.T("A deep pool of popular, well-rated films from any year.").Source, catTop,
		homeTpl(extend.T("Most Popular Films").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"), homeFloor(homeDeepRating, homeDeepVotes),
			limit(homeDeepPool))},
	{"home-trakt-trending-films", extend.T("Trakt Trending Films").Source, extend.T("Trakt's trending films, from a public MDBList mirror, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trakt Trending Films").Source, MediaMovie, mdblistSrc(homeTraktFilmsListURL), homeFloor(homeTrendFilmRating, homeTrendFilmVotes),
			sortBy("source", false), limit(homeTraktPool))},
	{"home-trakt-trending-series", extend.T("Trakt Trending Series").Source, extend.T("Trakt's trending series, from a public MDBList mirror, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trakt Trending Series").Source, MediaShow, mdblistSrc(homeTraktSeriesListURL), homeFloor(homeTrendSeriesRating, homeTrendSeriesVotes),
			sortBy("source", false), limit(homeTraktPool))},
}

func init() {
	templateDefs = append(templateDefs, homeTemplateDefs...)
}

func homeQualityTemplateIDs() []string {
	out := make([]string, len(homeTemplateDefs))
	for i, d := range homeTemplateDefs {
		out[i] = d.id
	}
	return out
}
