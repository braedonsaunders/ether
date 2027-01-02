package plugins

import (
	"context"
	"errors"
	"slices"
)

// uninstallOwner holds in plugins_kv the ids of removed plugins whose
// clean-up has not ended. No plugin id starts with an underscore.
const uninstallOwner = "_uninstall"

// cleanUp runs the uninstall hooks of a removed plugin for as long as the
// server runs, and returns a channel that closes when they have ended. The
// caller holds the plugin's settings lock.
func (m *Manager) cleanUp(id string) <-chan struct{} {
	done := make(chan struct{})
	m.mu.Lock()
	if m.cleanups == nil {
		m.cleanups = map[string]chan struct{}{}
	}
	m.cleanups[id] = done
	hooks := slices.Clone(m.uninstallHooks)
	m.mu.Unlock()
	finish := func() {
		m.mu.Lock()
		delete(m.cleanups, id)
		m.mu.Unlock()
		close(done)
	}
	started := m.deps.Background.Start(func(ctx context.Context) {
		defer finish()
		for _, fn := range hooks {
			fn(ctx, id)
		}
		// Cut short by the server's stop: the next start runs it again.
		if ctx.Err() != nil {
			return
		}
		if _, err := m.store.db.ExecContext(ctx, `DELETE FROM plugins_kv WHERE plugin=? AND kkey=?`, uninstallOwner, id); err != nil {
			m.log.Warn("plugin remove: record the end of the clean-up", "plugin", id, "err", err)
		}
		m.broadcast(ctx, id)
	})
	if !started {
		finish()
	}
	return done
}

// ResumeUninstalls starts again the clean-ups that had not ended when the
// server stopped. Call it after every OnUninstall registration.
func (m *Manager) ResumeUninstalls(ctx context.Context) error {
	rows, err := m.store.db.QueryContext(ctx, `SELECT kkey FROM plugins_kv WHERE plugin=?`, uninstallOwner)
	if err != nil {
		return err
	}
	defer rows.Close() //nolint:errcheck
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range ids {
		unlock := m.lockPluginSettings(id)
		_, err := m.store.record(ctx, id)
		switch {
		case errors.Is(err, ErrNotFound):
			m.cleanUp(id)
		case err == nil:
			// Installed again meanwhile: its data is not ours to remove.
			_, err = m.store.db.ExecContext(ctx, `DELETE FROM plugins_kv WHERE plugin=? AND kkey=?`, uninstallOwner, id)
		}
		unlock()
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

// lockForInstall takes the plugin's settings lock once no clean-up of an
// earlier removal of the same id is running, which would take the new
// installation's data with it.
func (m *Manager) lockForInstall(ctx context.Context, id string) (func(), error) {
	for {
		unlock := m.lockPluginSettings(id)
		m.mu.Lock()
		running := m.cleanups[id]
		m.mu.Unlock()
		if running == nil {
			return unlock, nil
		}
		unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
