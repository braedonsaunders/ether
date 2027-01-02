package store

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresIndexSharedMemory(t *testing.T) {
	for _, test := range []struct {
		name        string
		pgError     pgconn.PgError
		read, index bool
	}{
		{"localized DSM failure", pgconn.PgError{Code: "53100", File: "dsm_impl.c", Routine: "dsm_impl_posix", Message: "Kein Speicherplatz mehr auf dem Gerät"}, true, true},
		{"DSM routine only", pgconn.PgError{Code: "53100", Routine: "dsm_impl_posix"}, true, true},
		{"missing source fields", pgconn.PgError{Code: "53100"}, false, true},
		{"relation storage full", pgconn.PgError{Code: "53100", File: "md.c", Routine: "mdextend"}, false, false},
		{"different error", pgconn.PgError{Code: "53200", File: "dsm_impl.c"}, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := fmt.Errorf("build index: %w", &test.pgError)
			if got := postgresSharedMemory(err, true); got != test.index {
				t.Errorf("index retry=%t, want %t", got, test.index)
			}
			if got := postgresSharedMemory(err, false); got != test.read {
				t.Errorf("read fallback=%t, want %t", got, test.read)
			}
		})
	}
}
