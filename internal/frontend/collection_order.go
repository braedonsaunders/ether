package frontend

import "github.com/braedonsaunders/ether/internal/core"

type CollectionTabOrderSource = core.CollectionTabOrderSource

type CollectionOrderRequest = core.CollectionOrderRequest

const (
	CollectionOrderExisting     = core.CollectionOrderExisting
	CollectionOrderAlphabetical = core.CollectionOrderAlphabetical
	CollectionOrderNewest       = core.CollectionOrderNewest
	CollectionOrderUpdated      = core.CollectionOrderUpdated
	CollectionOrderSize         = core.CollectionOrderSize
)

var WithCollectionOrder = core.WithCollectionOrder

var SortCollectionHeaders = core.SortCollectionHeaders
