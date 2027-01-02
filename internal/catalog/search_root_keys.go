package catalog

import (
	"database/sql/driver"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
)

// A statement asks about one query for every row it reads.
var parsedNameQuery = core.LastValue[searchQuery]{Make: parseSearchQuery}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_search_name_rank", 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		query, _ := args[0].(string)
		title, _ := args[1].(string)
		year, _ := args[2].(int64)
		_, evidence := nameRanksOf(parsedNameQuery.Get(query))(core.Title{Title: title, Year: int(year)})
		return int64(evidence), nil
	})
}
