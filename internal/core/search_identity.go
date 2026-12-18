package core

// CanonicalSearchPage is a page of already-authorized search results after
// resolving duplicate catalogue identities.
type CanonicalSearchPage struct {
	Items            []Title
	Total            int
	ExactTitlePrefix int
}

// TitleSearchKey carries a stored root's relevance without loading the
// catalogue row. Non-title search sources use the same scores at merge time.
type TitleSearchKey struct {
	Key      RatingKey
	Score    float64
	NameRank TitleNameRank
}
