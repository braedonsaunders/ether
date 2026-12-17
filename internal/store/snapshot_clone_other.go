//go:build !linux && !darwin

package store

import (
	"context"
	"database/sql"
)

func cloneUpgradeSnapshot(context.Context, *sql.DB, string, string) bool { return false }
