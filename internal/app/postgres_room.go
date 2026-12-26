package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/store"
)

// checkPostgresRoom says in the log when the servers that are running can't all have the
// connections they may use. PostgreSQL then refuses some of them under load.
func (a *App) checkPostgresRoom(ctx context.Context, servers int) {
	if a.db == nil || !a.clustered() {
		return
	}
	room, err := store.PostgresRoom(ctx, a.db)
	if err != nil {
		a.log.Debug("PostgreSQL's connection limit was not read", "err", err)
		return
	}
	if need := servers * store.PostgresServerConnections; need > room {
		a.log.Warn("PostgreSQL allows fewer connections than the running Ether servers may need; raise max_connections",
			"servers", servers, "need", need, "allowed", room)
	}
}
