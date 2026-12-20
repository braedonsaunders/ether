package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// sqliteFixtureCopy feeds typed SQLite rows straight into COPY. The shared
// restore still checks migrations, maps columns, rebuilds derived state and
// verifies counts. Backup and durable cluster copies use the logical stream.
type sqliteFixtureCopy struct {
	tx     *sql.Tx
	tables []string
}

func (f *sqliteFixtureCopy) next(ctx context.Context) (*logicalTable, error) {
	if len(f.tables) == 0 {
		return nil, nil
	}
	table := f.tables[0]
	f.tables = f.tables[1:]
	rows, err := f.tx.QueryContext(ctx, `SELECT name FROM pragma_table_xinfo(?) WHERE hidden=0 ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	head := &logicalTable{Table: table}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		head.Columns = append(head.Columns, name)
	}
	return head, rows.Err()
}

func (f *sqliteFixtureCopy) copyRows(ctx context.Context, conn *sql.Conn, head *logicalTable, sourceCols, kinds []string, keep []int, onRows func(int64)) (int64, error) {
	cols := make([]string, len(keep))
	values := make([]any, len(keep))
	ptrs := make([]any, len(keep))
	for i, src := range keep {
		cols[i] = quoteIdent(sourceCols[src])
		ptrs[i] = &values[i]
	}
	rows, err := f.tx.QueryContext(ctx, "SELECT "+strings.Join(cols, ",")+" FROM "+quoteIdent(head.Table))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var n int64
	source := pgx.CopyFromFunc(func() ([]any, error) {
		if !rows.Next() {
			return nil, rows.Err()
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, value := range values {
			converted, err := fixtureCopyValue(value, kinds[i])
			if err != nil {
				return nil, fmt.Errorf("row %d column %s: %w", n+1, head.Columns[i], err)
			}
			values[i] = converted
		}
		n++
		if onRows != nil && n%restoreBatchRows == 0 {
			onRows(n)
		}
		return values, nil
	})
	var copied int64
	err = conn.Raw(func(driverConn any) error {
		pg, ok := driverConn.(interface{ PgxConn() *pgx.Conn })
		if !ok {
			return errors.New("store: COPY requires the Ether PostgreSQL driver")
		}
		var err error
		// Use the physical connection that owns the restore transaction.
		copied, err = pg.PgxConn().CopyFrom(ctx, pgx.Identifier{head.Table}, head.Columns, source)
		return err
	})
	if err == nil && copied != n {
		err = fmt.Errorf("COPY wrote %d of %d source rows", copied, n)
	}
	return copied, err
}

// SQLite reports the storage type of each value, which may differ from the
// declaration. Match the logical stream's conversions for scalar values.
func fixtureCopyValue(value any, kind string) (any, error) {
	if v, ok := value.([]byte); ok && kind != kindBlob {
		value = string(v)
	}
	switch v := value.(type) {
	case bool:
		if v {
			return fixtureCopyValue(int64(1), kind)
		}
		return fixtureCopyValue(int64(0), kind)
	case int64:
		switch kind {
		case kindText:
			return strconv.FormatInt(v, 10), nil
		case kindReal:
			return float64(v), nil
		}
	case float64:
		switch kind {
		case kindText:
			return strconv.FormatFloat(v, 'g', -1, 64), nil
		case kindInteger:
			if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
				return int64(v), nil
			}
		}
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano), nil
	case string:
		switch kind {
		case kindBlob:
			return base64.StdEncoding.DecodeString(v)
		case kindInteger:
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return n, nil
			}
		case kindReal:
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				return n, nil
			}
		}
	}
	return value, nil
}
