package personalize

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
)

// ShownHomeRows names for each row of a Home that was made before what the page has for it
// now: the row of the page it comes from, and all that says what is in it and how it looks,
// but not its place. A row that was removed, hidden or taken from this viewer has no name,
// and one that was changed has another. ids are those the apps know the rows by.
func (e *Engine) ShownHomeRows(ctx context.Context, user *core.User, ids []string) map[string]string {
	ctx = core.WithCatalogViewer(ctx, user)
	viewer := userID(user)
	pl := e.planFor(ctx, viewer, surfHome)
	hc := core.NewHubContext(e.now().In(e.loc), "", "", "")
	slots := 0
	for _, r := range pl.rules {
		if r.Source == KindPickedByEther && r.active(viewer, hc) {
			slots++
		}
	}
	names := make(map[string]string, len(ids))
	for _, id := range ids {
		row := core.HomeRow{HubID: id, Kind: hubKind(id)}
		r := pl.match(row)
		var made []any
		switch {
		case r != nil && r.active(viewer, hc) && r.row != nil:
			made = []any{r.Row, r.row.Source, r.row.Scope, r.row.Name, r.Look, r.row.CollectionPage}
		case r != nil:
			continue
		case pl.canFillSuggestion(row, viewer, hc), !pl.page.ListOrder && !pl.onlyFixed() && suggestionKind(row.Kind):
			made = []any{"picked", id, slots} // which one goes with a slot can't be told
		default:
			continue
		}
		if doc, err := json.Marshal(made); err == nil {
			sum := sha256.Sum256(doc)
			names[id] = hex.EncodeToString(sum[:12])
		}
	}
	return names
}
