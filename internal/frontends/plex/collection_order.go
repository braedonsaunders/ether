package plex

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func plexCollectionOrder(sort string) frontend.CollectionOrderRequest {
	field, _, _ := strings.Cut(sort, ",")
	name, direction, _ := strings.Cut(field, ":")
	switch strings.ToLower(name) {
	case "title", "titlesort":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderAlphabetical, Reverse: strings.EqualFold(direction, "desc")}
	case "addedat", "originallyavailableat":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderNewest, Reverse: !strings.EqualFold(direction, "desc")}
	case "updatedat":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderUpdated, Reverse: !strings.EqualFold(direction, "desc")}
	case "childcount":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderSize, Reverse: !strings.EqualFold(direction, "desc")}
	}
	return frontend.CollectionOrderRequest{}
}
