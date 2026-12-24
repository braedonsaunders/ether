package app

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// arrImporter reads a Sonarr or Radarr for the imports of one term of the leader
// (keep.Imports), on one goroutine.
type arrImporter struct {
	app   *App
	links map[string]arrLinkReader // by connection
}

type arrLinkReader struct {
	read func(path string) string
	at   time.Time
}

// arrLinksLife is how long the folders of a connection are taken as they were.
const arrLinksLife = 10 * time.Minute

func (a *App) keptImports(sources func() match.Sources) *runner.Imports {
	return &runner.Imports{Term: func(leader *keep.Store) *keep.Imports {
		with := sources()
		with.Store = leader
		find := &match.Finder{Sources: with, Known: a.resolver.KnownForKeep, Names: a.debrid.KeepAccountNames}
		from := &arrImporter{app: a}
		return &keep.Imports{Store: leader, Read: from.read, Came: from.came, Find: find.Find, Prepare: find.Prepare,
			Forget: func() { find.Forget(); from.links = nil },
			Resolve: func(ctx context.Context, show bool, ids core.IDs) (core.RatingKey, error) {
				return a.collections.ResolveArrTitle(behind(ctx), show, ids)
			},
			Episodes: a.catalog.StoredEpisodeList, Load: a.loadImported, Profile: a.keepProfile, AddsOn: a.debrid.KeepAddsAvailable, Known: a.keptImportsKnown}
	}}
}

// keptImportsKnown reports whether every live server knows imports.
func (a *App) keptImportsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.ImportStep)
}

// loadImported has the catalogue load these seasons of a show, behind what people ask.
func (a *App) loadImported(ctx context.Context, show core.RatingKey, seasons []int) error {
	ctx = behind(ctx)
	if _, err := a.catalog.Get(ctx, show); err != nil {
		return err
	}
	if _, err := a.catalog.RefreshSchedule(ctx, show); err != nil {
		return err
	}
	_, err := a.catalog.LoadSeasons(ctx, show, seasons)
	return err
}

var errNoArr = errors.New("the connection is not there any more, or is switched off")

func (i *arrImporter) read(ctx context.Context, source string, item int, t keep.ImportTitle) (keep.ImportTitle, error) {
	row, ok := i.app.arrConnection(source)
	if !ok {
		return t, errNoArr
	}
	links, ok := i.links[source]
	if !ok || time.Since(links.at) > arrLinksLife {
		links = arrLinkReader{i.app.arrLinks(ctx, row), time.Now()}
		if i.links == nil {
			i.links = map[string]arrLinkReader{}
		}
		i.links[source] = links
	}
	if t.Show {
		episodes, err := collections.ReadArrShow(ctx, row, collections.ArrTitle{ID: item, Path: t.Folder})
		if err != nil {
			return t, err
		}
		importShow(&t, episodes)
	}
	for n, c := range t.Copies {
		if link := links.read(c.Path); link != "" {
			c.From = append(c.From, link)
		}
		c.Path = "" // it has been of use
		t.Copies[n] = c
	}
	return t, nil
}

func (i *arrImporter) came(ctx context.Context, source string, files map[int]bool) (map[int]keep.ImportCopy, error) {
	row, ok := i.app.arrConnection(source)
	if !ok {
		return nil, errNoArr
	}
	from, err := collections.ReadArrImports(ctx, row, files)
	out := make(map[int]keep.ImportCopy, len(from))
	for id, how := range from {
		var c collections.ArrCopy
		c.Came(how)
		out[id] = importCopy(c)
	}
	return out, err
}

func importCopy(c collections.ArrCopy) keep.ImportCopy {
	out := keep.ImportCopy{File: c.FileID, Size: c.Size, Path: c.Path, Hash: c.Hash, Other: c.Other, Name: c.Name}
	if c.From != "" {
		out.From = []string{c.From}
	}
	return out
}

// importShow puts the episodes and files into t. An episode of a show that is not wanted
// is not either, whatever its own flag says: Sonarr goes by both.
func importShow(t *keep.ImportTitle, episodes []collections.ArrShowEpisode) {
	t.Episodes, t.Copies = nil, nil
	for _, e := range episodes {
		to := keep.ImportEpisode{TVDB: e.TVDB, Season: e.Season, Episode: e.Number, Aired: e.AirDate, Wanted: t.Wanted && e.Monitored}
		if e.Copy != nil {
			to.File = e.Copy.FileID
			if !slices.ContainsFunc(t.Copies, func(c keep.ImportCopy) bool { return c.File == to.File }) {
				t.Copies = append(t.Copies, importCopy(*e.Copy))
			}
		}
		t.Episodes = append(t.Episodes, to)
	}
}

// importItems are the titles of a library that there is something to do for: those that
// are wanted there, and others that have a file.
func importItems(kind string, titles []collections.ArrTitle) (out []keep.ImportItem) {
	for _, t := range titles {
		i := keep.ImportItem{Item: t.ID, ArrProfile: t.QualityProfileID, ImportTitle: keep.ImportTitle{Name: t.Title, Year: t.Year,
			IDs: core.IDs{TMDB: t.TMDB, TVDB: t.TVDB, IMDB: strings.TrimSpace(t.IMDB)}, Wanted: t.Monitored}}
		has := false
		if kind == "sonarr" {
			i.Show, i.Folder, i.Shows, has = true, t.Path, importPolicy(t), t.Statistics.EpisodeFileCount > 0
		} else if c := t.Film(); c != nil {
			i.Copies, has = []keep.ImportCopy{importCopy(*c)}, true
		}
		if t.Monitored || has {
			out = append(out, i)
		}
	}
	return out
}

// importPolicy is what a show wants as a whole: its seasons that are wanted, the specials
// among them, and what is new. Every season with what is new is all of it.
func importPolicy(t collections.ArrTitle) keep.Policy {
	p := keep.Policy{All: true, Future: !strings.EqualFold(t.MonitorNew, "none")}
	for _, s := range t.Seasons {
		switch {
		case s.Number == 0:
			p.Specials = s.Monitored
		case s.Monitored:
			p.Seasons = append(p.Seasons, s.Number)
		default:
			p.All = false
		}
	}
	if p.All = p.All && p.Future; p.All {
		p.Seasons = nil
	}
	return p
}

// importErrors are the answers to what can go wrong with an import.
var importErrors = []struct {
	err    error
	status int
	code   string
	text   string
}{
	{keep.ErrForbidden, http.StatusForbidden, "forbidden", "Only the owner can do this."},
	{keep.ErrPending, http.StatusConflict, "keep_updating", "Ether is updating what it keeps, or another server is still on an older version. Try again shortly."},
	{keep.ErrImporting, http.StatusConflict, "import_running", "An import from this server is running already."},
	{keep.ErrImportUnread, http.StatusConflict, "import_unread", "Ether is still reading this server."},
	{keep.ErrImportProfile, http.StatusBadRequest, "import_profile", "One of the chosen quality profiles is not there any more."},
	{keep.ErrNotFound, http.StatusNotFound, "no_import", "There is no import from this server."},
}

func writeImportError(w http.ResponseWriter, err error) {
	for _, e := range importErrors {
		if errors.Is(err, e.err) {
			libJSON(w, e.status, map[string]string{"code": e.code, "error": e.text})
			return
		}
	}
	libError(w, http.StatusBadGateway, err.Error())
}

type arrImportProfile struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Titles int    `json:"titles"`
	// Profile is the one of the same name here, empty if there is none.
	Profile string `json:"profile,omitempty"`
}

type arrImportLeftOut struct {
	Name     string   `json:"name"`
	Year     int      `json:"year,omitempty"`
	Why      string   `json:"why"`
	Episodes []string `json:"episodes,omitempty"`
}

// arrImportShown is how many titles that are left out the summary names.
const arrImportShown = 200

type arrImportDTO struct {
	State  string `json:"state"`         // none, reading, ready or running
	Off    bool   `json:"off,omitempty"` // Keep is switched off: nothing goes on
	Titles int    `json:"titles"`
	Read   int    `json:"read"`
	Waits  int    `json:"waits,omitempty"`
	// WaitsFor names the accounts that titles wait for because they cannot be read.
	WaitsFor []string `json:"waitsFor,omitempty"`
	// NoAdds says that no account takes adds: what is not on them waits.
	NoAdds   bool `json:"noAdds,omitempty"`
	Films    int  `json:"films"`
	Shows    int  `json:"shows"`
	Episodes int  `json:"episodes"`
	Files    int  `json:"files"`
	Disk     int  `json:"disk"`
	Unwanted int  `json:"unwanted"`
	Kept     int  `json:"kept"`

	Profiles []arrImportProfile `json:"profiles,omitempty"`
	Choices  []string           `json:"choices,omitempty"` // every profile here
	Unknown  int                `json:"unknown"`
	LeftOut  []arrImportLeftOut `json:"leftOut,omitempty"`
	// Cut names the accounts whose list Ether cannot see to its end.
	Cut []string `json:"cut,omitempty"`
}

// arrImport serves /api/arr-integrations/{connection}/keep: what a Sonarr or Radarr has
// comes into Keep. A GET says how far that is, a POST has the server read, one to
// /confirm brings in what was read, and a DELETE ends it.
func (c *librariesConsole) arrImport(w http.ResponseWriter, r *http.Request) {
	a, ctx := c.app, r.Context()
	s := a.keptService()
	row, ok := a.arrConnection(r.PathValue("connection"))
	if s == nil || a.debrid == nil || !ok {
		libError(w, http.StatusNotFound, "This connection is not there, or is switched off")
		return
	}
	access, _ := admin.RequestAccess(ctx)
	p := admin.KeptPrincipal(access)
	if !p.Owner {
		writeImportError(w, keep.ErrForbidden)
		return
	}
	if r.Method == http.MethodPost && !a.keepOn() {
		libJSON(w, http.StatusConflict, map[string]string{"code": "keep_off", "error": "Keep is switched off."})
		return
	}
	var err error
	switch {
	case r.Method == http.MethodDelete:
		err = s.StopImport(ctx, p, row.ID)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/confirm"):
		var body struct {
			Profiles map[int]string `json:"profiles"`
			Disk     bool           `json:"disk"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		err = s.ConfirmImport(ctx, p, row.ID, keep.ImportConfirm{Profiles: body.Profiles, Disk: body.Disk})
	case r.Method == http.MethodPost:
		var titles []collections.ArrTitle
		if titles, err = collections.ReadArrTitles(ctx, row); err == nil {
			err = s.BeginImport(ctx, p, row.ID, importItems(row.Kind, titles))
		}
	}
	if err != nil {
		writeImportError(w, err)
		return
	}
	out, err := a.arrImportNow(ctx, s, p, row)
	if err != nil {
		writeImportError(w, err)
		return
	}
	libJSON(w, http.StatusOK, out)
}

func (a *App) arrImportNow(ctx context.Context, s *keep.Service, p keep.Principal, row config.ArrIntegration) (arrImportDTO, error) {
	sum, err := s.Import(ctx, p, row.ID)
	if errors.Is(err, keep.ErrNotFound) {
		return arrImportDTO{State: "none", Off: !a.keepOn()}, nil
	}
	if err != nil {
		return arrImportDTO{}, err
	}
	out := arrImportDTO{State: "reading", Off: !a.keepOn(), Titles: sum.Titles, Read: sum.Read, Waits: sum.Waits, Films: sum.Films, Shows: sum.Shows, Episodes: sum.Episodes,
		Files: sum.Files, Disk: sum.Disk, Unwanted: sum.Unwanted, Kept: sum.Kept, Unknown: len(sum.Unknown)}
	labels := func(providers []string) (out []string) {
		for _, of := range a.keptAccounts().Services {
			if slices.Contains(providers, of.ProviderID) && !slices.Contains(out, of.Label) {
				out = append(out, of.Label)
			}
		}
		return out
	}
	if sum.Running {
		out.State, out.WaitsFor = "running", labels(sum.WaitsFor)
	}
	out.NoAdds = (sum.Running || sum.Ready) && !a.debrid.KeepAddsAvailable()
	if !sum.Ready {
		return out, nil
	}
	out.State = "ready"
	profiles, err := collections.ReadArrProfileNames(ctx, row)
	if err != nil {
		return arrImportDTO{}, err
	}
	for _, o := range profiles {
		if n := sum.Profiles[o.ID]; n > 0 {
			to := arrImportProfile{ID: o.ID, Name: o.Name, Titles: n}
			if s.KnownProfile(o.Name) {
				to.Profile = o.Name
			}
			out.Profiles = append(out.Profiles, to)
		}
	}
	for _, q := range a.cfg.Read().Quality.Profiles {
		out.Choices = append(out.Choices, q.Name)
	}
	for _, t := range sum.Unknown[:min(len(sum.Unknown), arrImportShown)] {
		out.LeftOut = append(out.LeftOut, arrImportLeftOut{t.Name, t.Year, string(t.Why), t.Episodes})
	}
	out.Cut = labels(a.debrid.KeepCutLists())
	return out, nil
}
