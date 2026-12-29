package store

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresIndexSharedMemory(t *testing.T) {
	for _, test := range []struct {
		name    string
		pgError pgconn.PgError
		retry   bool
	}{
		{"localized DSM failure", pgconn.PgError{Code: "53100", File: "dsm_impl.c", Routine: "dsm_impl_posix", Message: "Kein Speicherplatz mehr auf dem Gerät"}, true},
		{"DSM routine only", pgconn.PgError{Code: "53100", Routine: "dsm_impl_posix"}, true},
		{"missing source fields", pgconn.PgError{Code: "53100"}, true},
		{"relation storage full", pgconn.PgError{Code: "53100", File: "md.c", Routine: "mdextend"}, false},
		{"different error", pgconn.PgError{Code: "53200", File: "dsm_impl.c"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := fmt.Errorf("build index: %w", &test.pgError)
			if got := postgresIndexSharedMemory(err); got != test.retry {
				t.Errorf("retry=%t, want %t", got, test.retry)
			}
		})
	}
}
