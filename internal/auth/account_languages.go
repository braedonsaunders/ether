package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

const (
	accountLanguagesVersion = 14
	addLanguageInheritance  = `ALTER TABLE auth_users ADD COLUMN inherits_languages INTEGER NOT NULL DEFAULT 0`
	createLanguageFallback  = `CREATE TABLE auth_language_fallback (id INTEGER PRIMARY KEY, languages TEXT NOT NULL)`
)

func init() {
	store.RegisterAfter("auth", "trackprefs")
	// Both dialects bind an apply function below. This text names the seeded
	// fallback row so a logical restore can target a freshly migrated store.
	store.Register("auth", accountLanguagesVersion, addLanguageInheritance+"; "+createLanguageFallback+
		`; INSERT INTO auth_language_fallback(id,languages) VALUES(1,'["en"]')`)
	store.RegisterSQLiteApply("auth", accountLanguagesVersion, func(ctx context.Context, tx *sql.Tx) error {
		return migrateAccountLanguages(ctx, tx, `
SELECT COALESCE(NULLIF(json_extract(rules, '$.audioLanguages'), '[]'), languages) AS audio,
       COALESCE(NULLIF(json_extract(rules, '$.subtitleLanguages'), '[]'), languages) AS subtitles
FROM auth_language_fallback LEFT JOIN trackprefs_rules ON user_id=0 WHERE id=1`)
	})
	store.RegisterPostgresApply("auth", accountLanguagesVersion, func(ctx context.Context, tx *sql.Tx) error {
		return migrateAccountLanguages(ctx, tx, `
SELECT COALESCE(NULLIF(NULLIF(CAST(CAST(rules AS JSONB)->'audioLanguages' AS TEXT), '[]'), 'null'), languages) AS audio,
       COALESCE(NULLIF(NULLIF(CAST(CAST(rules AS JSONB)->'subtitleLanguages' AS TEXT), '[]'), 'null'), languages) AS subtitles
FROM auth_language_fallback LEFT JOIN trackprefs_rules ON user_id=0 WHERE id=1`)
	})
	store.RegisterRestore("auth_account_languages", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, "auth") >= accountLanguagesVersion {
			return nil, nil
		}
		return backfillAccountLanguages, nil
	})
}

type migrationLanguageKey struct{}

// WithAccountLanguage supplies the catalogue language during database upgrades.
func WithAccountLanguage(ctx context.Context, language string) context.Context {
	return context.WithValue(ctx, migrationLanguageKey{}, language)
}

func fallbackLanguageJSON(language string) string {
	tag, ok := langtag.ParseBCP47(language)
	if !ok || tag.Primary == "und" {
		tag, _ = langtag.ParseBCP47(config.Defaults("").Catalog.Language)
	}
	return viewerLanguagesJSON([]string{tag.Primary})
}

func migrateAccountLanguages(ctx context.Context, tx *sql.Tx, defaultsQuery string) error {
	if _, err := tx.ExecContext(ctx, addLanguageInheritance); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, createLanguageFallback); err != nil {
		return err
	}
	language, _ := ctx.Value(migrationLanguageKey{}).(string)
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth_language_fallback(id,languages) VALUES(1,?)`, fallbackLanguageJSON(language)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE VIEW auth_language_defaults AS `+defaultsQuery); err != nil {
		return err
	}
	return backfillAccountLanguages(ctx, tx)
}

func backfillAccountLanguages(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE auth_users SET inherits_languages=1,
		audio_languages=(SELECT audio FROM auth_language_defaults),
		subtitle_languages=(SELECT subtitles FROM auth_language_defaults)
		WHERE audio_languages='[]' AND subtitle_languages='[]'
		AND NOT EXISTS (SELECT 1 FROM trackprefs_rules WHERE user_id=auth_users.id)`)
	return err
}

// SetAccountLanguageFallback also handles stores opened before shared catalogue
// settings were available, such as a node joining an existing cluster.
func SetAccountLanguageFallback(ctx context.Context, db *sql.DB, language string) (bool, error) {
	languages := fallbackLanguageJSON(language)
	res, err := db.ExecContext(ctx, `UPDATE auth_language_fallback SET languages=? WHERE id=1 AND languages<>?`, languages, languages)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}

// InsertAccountSQL is the common account insertion statement. The caller owns
// conflict policy, membership checks, and any accompanying identity writes.
func InsertAccountSQL(columns, values, suffix string) string {
	return accountInsertPrefix(columns) + ` VALUES ((SELECT audio FROM auth_language_defaults),
		(SELECT subtitles FROM auth_language_defaults), 1, ` + values + `) ` + suffix
}

func accountInsertPrefix(columns string) string {
	return `INSERT INTO auth_users (audio_languages, subtitle_languages, inherits_languages, ` + columns + `)`
}

// SyncTrackLanguages mirrors the current saved lists. Read the rule under the
// viewer lock so delayed save or reset callbacks cannot restore older lists.
func (s *Service) SyncTrackLanguages(ctx context.Context, user int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET updated_at=updated_at WHERE id=? AND active=1`, user); err != nil {
		return err
	}
	rules, err := loadTrackLanguageRules(ctx, tx, user)
	if err != nil {
		return err
	}
	var changed bool
	if rules == nil {
		result, err := tx.ExecContext(ctx, `UPDATE auth_users SET inherits_languages=1,
			audio_languages=(SELECT audio FROM auth_language_defaults),
			subtitle_languages=(SELECT subtitles FROM auth_language_defaults), updated_at=?
			WHERE id=? AND active=1 AND inherits_languages=0`, s.o.Now().Unix(), user)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed = n != 0
	} else {
		changed, err = s.WriteTrackLanguages(ctx, tx, user, rules.AudioLanguages, rules.SubtitleLanguages)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed {
		return s.TrackLanguagesCommitted(context.WithoutCancel(ctx))
	}
	return nil
}

func loadTrackLanguageRules(ctx context.Context, tx *sql.Tx, user int64) (*trackprefs.Rules, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT rules FROM trackprefs_rules WHERE user_id=?`, user).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rules trackprefs.Rules
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, err
	}
	return &rules, nil
}

// mirrorMergedTrackLanguages keeps the target account in sync if the merge
// moved its source's rules or kept the target's existing rules.
func (s *Service) mirrorMergedTrackLanguages(ctx context.Context, tx *sql.Tx, user int64) error {
	rules, err := loadTrackLanguageRules(ctx, tx, user)
	if err != nil || rules == nil {
		return err
	}
	_, err = s.UpdateViewerLanguagesInTransaction(ctx, tx, user, rules.AudioLanguages, rules.SubtitleLanguages)
	return err
}

// PersonalAudioLanguages exposes the account's own audio layer to trackprefs.
// Inherited account mirrors would otherwise override frontend account layers.
func (s *Service) PersonalAudioLanguages(user int64) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r := s.users[user]; r != nil && r.Active && !r.inheritsLanguages {
		return append([]string(nil), r.AudioLanguages...)
	}
	return nil
}
