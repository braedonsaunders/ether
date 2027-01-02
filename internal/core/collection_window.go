package core

// CollectionWindow is the beginning of a collection as a viewer has it.
type CollectionWindow struct {
	Items []Title // in the collection's order
	Whole bool    // there are no more
}
