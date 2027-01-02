// Package rowset collects query results from database/sql and store readers.
package rowset

// Rows is the common cursor returned by QueryContext and store.QueryRead.
type Rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}

// Values reads the single column of a query in result order.
func Values[T any](rows Rows, queryErr error) ([]T, error) {
	return Collect(rows, queryErr, func(v *T) error { return rows.Scan(v) })
}

// Collect closes the cursor after scanning each row into a fresh value.
// Scan errors discard the result. An iteration error accompanies the rows
// already read, matching the callers' previous rows.Err() behavior.
func Collect[T any](rows Rows, queryErr error, scan func(*T) error) ([]T, error) {
	if queryErr != nil {
		return nil, queryErr
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var item T
		if err := scan(&item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
