package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/selfservice"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// A viewer's own hide rules (My settings) sit on top of the catalogue rules
// that apply to them: the household's, or the owner's set for them. They
// can only hide more. A viewer never changes the mode, the owner's rules,
// exemptions or the default; those stay owner-only.

// maxPolicyRules is libraryfilter's limit for one policy. A viewer's hides
// use only the room the owner's rules leave, so they never break them.
const maxPolicyRules = 34

// viewerHides is one viewer's own hide rules and their revision.
type viewerHides struct {
	rules    []core.LibraryExclusion
	revision int64
}

// readViewerHides loads every viewer's own hide rules.
func (c *Catalog) readViewerHides(ctx context.Context) (map[int64]viewerHides, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT viewer_id,document,revision FROM `+selfservice.Table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]viewerHides{}
	for rows.Next() {
		var id, revision int64
		var raw string
		if err := rows.Scan(&id, &raw, &revision); err != nil {
			return nil, err
		}
		var doc selfservice.Document
		if json.Unmarshal([]byte(raw), &doc) != nil || len(doc.HideRules) == 0 {
			continue
		}
		out[id] = viewerHides{rules: viewerHideRules(doc.HideRules), revision: revision}
	}
	return out, rows.Err()
}

// viewerHideRules keeps a viewer's rules hide-only, whatever was stored.
func viewerHideRules(rules []core.LibraryExclusion) []core.LibraryExclusion {
	out := make([]core.LibraryExclusion, 0, min(len(rules), selfservice.MaxHideRules))
	for _, rule := range core.NormalizeLibraryRules(rules) {
		if len(out) == selfservice.MaxHideRules {
			break
		}
		if rule.Action != "" && rule.Action != "hide" {
			continue
		}
		if rule.Scope == core.VisibilityLibrary || core.IsSeasonRule(rule) {
			continue
		}
		rule.Action = "hide"
		out = append(out, rule)
	}
	return out
}

// hidesFor picks the hides for one library ("movie" or "show"), within the
// room owner rules leave in that policy.
func hidesFor(hides []core.LibraryExclusion, mediaType string, owner int) []core.LibraryExclusion {
	room := maxPolicyRules - owner
	out := make([]core.LibraryExclusion, 0, len(hides))
	for _, rule := range hides {
		if len(out) >= room {
			break
		}
		if mediaType == "" || rule.MediaType == mediaType || rule.MediaType == "mixed" || rule.MediaType == "" {
			out = append(out, rule)
		}
	}
	return out
}

// compileViewerRulesWithHides compiles a viewer's rules with their own
// hides. A hide that no longer compiles is dropped rather than closing the
// viewer's whole catalogue.
func (c *Catalog) compileViewerRulesWithHides(ctx context.Context, p ViewerRules, pol LibraryPolicies, hides []core.LibraryExclusion) (*libraryfilter.Filter, error) {
	if len(hides) > 0 {
		f, err := compileViewerRulesDocument(p, pol, hides...)
		if err == nil {
			return c.bindLibraryRules(ctx, f)
		}
		c.log.Warn("catalog: viewer hide rules skipped", "err", err)
	}
	return c.compileViewerRules(ctx, p, pol)
}

// viewerHideFields are the fields a viewer's own hide rule may test.
var viewerHideFields = map[string]bool{
	"genre": true, "keyword": true, "title": true, "contentRating": true,
	"studio": true, "network": true, "country": true, "language": true,
}

// ValidateViewerHides checks a viewer's own hide rules before they are
// stored: hide only, at most selfservice.MaxHideRules, simple fields, no
// library-only or season rules.
func ValidateViewerHides(rules []core.LibraryExclusion) error {
	if len(rules) > selfservice.MaxHideRules {
		return fmt.Errorf("use at most %d hide rules", selfservice.MaxHideRules)
	}
	for i, rule := range rules {
		if rule.Action != "" && rule.Action != "hide" {
			return fmt.Errorf("rule %d: your own rules can only hide titles", i+1)
		}
		if rule.Scope == core.VisibilityLibrary || core.IsSeasonRule(rule) {
			return fmt.Errorf("rule %d: choose movies, shows or both", i+1)
		}
		for _, condition := range rule.Rules {
			if !viewerHideFields[condition.Field] {
				return fmt.Errorf("rule %d: this kind of rule is not available", i+1)
			}
		}
	}
	_, err := libraryfilter.CompilePolicy(slices.Clone(rules), "show")
	return err
}

// ReloadViewerHides follows a viewer's change to their own hide rules.
func (c *Catalog) ReloadViewerHides(ctx context.Context, id int64) error {
	c.configUpdateMu.Lock()
	defer c.configUpdateMu.Unlock()
	if err := c.reloadViewerRules(ctx); err != nil {
		return err
	}
	c.viewerRules.RLock()
	iv, onWrite := c.viewerRules.bus, c.viewerRules.onWrite
	c.viewerRules.RUnlock()
	iv.Notify(fmt.Sprint(id))
	if onWrite != nil {
		onWrite(context.WithoutCancel(ctx), id)
	}
	return nil
}

// RecordViewerHideInputs records what a viewer's hide rules read, before
// the rules are stored. Recording more than is stored is harmless.
func (c *Catalog) RecordViewerHideInputs(ctx context.Context, rules []core.LibraryExclusion) error {
	in := viewerpolicy.Inputs{}
	viewerpolicy.RulesInputs(in, rules)
	if len(in) == 0 {
		return nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := viewerpolicy.AddInputs(ctx, c.db, tx, viewerpolicy.SourceRules, in); err != nil {
		return err
	}
	return tx.Commit()
}

// readViewerHideInputs adds what every viewer's hide rules read to in, for
// ReadViewerRulesInputs.
func readViewerHideInputs(ctx context.Context, tx *sql.Tx, in viewerpolicy.Inputs) error {
	rows, err := tx.QueryContext(ctx, `SELECT document FROM `+selfservice.Table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var doc selfservice.Document
		if json.Unmarshal([]byte(raw), &doc) == nil {
			viewerpolicy.RulesInputs(in, doc.HideRules)
		}
	}
	return rows.Err()
}
