package core

// CanonicalSearchPage is a page of already-authorized search results after
// resolving duplicate catalogue identities.
type CanonicalSearchPage struct {
	Items            []Title
	Total            int
	ExactTitlePrefix int
}
