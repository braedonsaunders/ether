package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// KeepNames are the torrents of an account by the names it lists them under
// (KeepNameKey). A name says where to look, never what an item is: that is for
// its files. Listed is each torrent's name by its hash. Err is why the names are not
// known now; a list that goes on after what Ether reads of one is none (KeepCutLists).
type KeepNames struct {
	ProviderID, Kind string
	Hashes           map[string][]string
	Listed           map[string]string
	Err              error
}

// KeepNameKey is what names of one torrent agree in: Real-Debrid lists a
// torrent of one file under that file's name, others under its own.
func KeepNameKey(name string) string { return strings.ToLower(withoutVideoExt(name)) }

func withoutVideoExt(name string) string {
	name = strings.TrimSpace(name)
	if isVideo(name) {
		name = strings.TrimSuffix(name, path.Ext(name))
	}
	return name
}

// KeepAccountNames reads the names of what each account with a library listing
// holds. It is a reading of its own, for who has only a name to go by: Keep
// itself goes by hashes, and its readings have no names.
func (s *Service) KeepAccountNames(ctx context.Context) []KeepNames {
	var out []KeepNames
	for _, e := range s.active() {
		cfg := e.config()
		if !keepPolicies[cfg.Kind].lists {
			continue
		}
		n := KeepNames{ProviderID: cfg.ID, Kind: cfg.Kind, Hashes: map[string][]string{}, Listed: map[string]string{}}
		seen := map[[2]string]bool{}
		n.Err = s.readForKeep(ctx, e, func() bool { return s.entryByID(cfg.ID) == e }, func(ctx context.Context) error {
			err := listKeepNames(ctx, e.p, func(hash, name string) {
				hash, key := normalizeBareHash(hash), KeepNameKey(name)
				if hash != "" && key != "" && !seen[[2]string{key, hash}] {
					seen[[2]string{key, hash}] = true
					n.Hashes[key], n.Listed[hash] = append(n.Hashes[key], hash), withoutVideoExt(name)
				}
			})
			scrubProviderError(ctx, &err, cfg.APIKey)
			return err
		})
		cut := IsListBudgetStop(n.Err) || errors.Is(n.Err, errListOpen) && !errors.Is(n.Err, errKeepListChanged)
		if cut {
			n.Err = nil
		}
		if n.Err == nil {
			e.namesCut.Store(cut)
		}
		out = append(out, n)
	}
	return out
}

// listKeepNames passes each torrent of the listing on, by the pages Keep reads.
func listKeepNames(ctx context.Context, p Provider, take func(hash, name string)) error {
	get := apiRequest{method: http.MethodGet, strict: true}
	switch p := p.(type) {
	case *realDebrid:
		_, _, err := p.listPages(ctx, true, rdKeepBounds, func(ctx context.Context, r apiRequest) ([]rdListItem, error) {
			page, body, err := p.keepListPage(ctx, r)
			if err != nil || len(body) == 0 { // a 204 has no body
				return page, err
			}
			return page, eachKeepName(body, func(r struct{ Hash, Filename string }) { take(r.Hash, r.Filename) })
		})
		return err
	case *allDebrid:
		get.path = "/v4.1/magnet/status"
		raw, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		var list struct{ Magnets json.RawMessage }
		if json.Unmarshal(raw, &list) != nil {
			return ErrListIncomplete
		}
		return eachKeepName(list.Magnets, func(r struct{ Hash, Filename string }) { take(r.Hash, r.Filename) })
	case *torBox:
		_, shown, _, err := p.keepTorrents(ctx)
		for _, r := range shown {
			take(r.Row.Hash, r.Row.Name)
		}
		return err
	case *debridLink:
		get.path = "/seedbox/list"
		get.query = url.Values{"perPage": {"100"}}
		raw, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		rows := 0
		err = eachKeepName(raw, func(r struct{ HashString, Name string }) { rows++; take(r.HashString, r.Name) })
		if err == nil && rows >= 100 {
			return errListOpen
		}
		return err
	case *offcloud:
		get.path = "/cloud/history"
		raw, err := p.do(ctx, get, nil)
		if err != nil {
			return err
		}
		return eachKeepName(raw, func(r struct{ OriginalLink, FileName string }) {
			if hash, skip := keepCloudHash(r.OriginalLink); !skip {
				take(hash, r.FileName)
			}
		})
	}
	return nil // Torrin names no torrent
}

// eachKeepName reads the rows of a listing by themselves: one that is odd is
// left out, and so is a field of another type.
func eachKeepName[T any](raw json.RawMessage, take func(T)) error {
	rows, _, err := keepElements(raw, func(*T) bool { return true })
	for _, r := range rows {
		take(r)
	}
	if rows != nil && errors.Is(err, errListOpen) {
		return nil
	}
	return err
}

// KeepCutLists are the accounts whose list went on after what Ether reads of one, the
// last time this server read its items or their names: an item behind that is not known.
func (s *Service) KeepCutLists() (out []string) {
	for _, e := range s.active() {
		if last := e.keepKnown().lastReading(); e.namesCut.Load() || last != nil && len(last.reach.limit) > 0 {
			out = append(out, e.config().ID)
		}
	}
	return out
}
