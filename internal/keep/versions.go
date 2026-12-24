package keep

import "github.com/braedonsaunders/ether/internal/store"

// A title can be kept in several versions, each with a profile and a copy of its own.
//
// Its first row (AutoSlot) is the title: it is there as long as the title is kept, and
// it alone has the reasons. It also stands for the household's first version, or for
// none (has_version 0), when a person wants the title in others only. Every further
// version has a row of its own, whose version_of is the first one and whose slot is the
// name the household gave the version. No row ever gets another id, slot or first row:
// open adds, losses and the reasons of episodes name it by its number.
//
// Its versions_set says that a person chose the versions of this title (SetVersions), also
// where they are those of the household: a change of the household's is not for it. An
// episode that only its show keeps goes by the show's.
//
// So whoever asks who wants a row asks its title (titleSQL). What is asked of the row
// itself is its copy, its job, its loss and its episode. Whether a title ever had a copy
// is asked of all its rows (titleHeldSQL), for an end takes all of them.
//
// The columns are there, and count as there, before a server listens. The index, which the
// end of a first row takes the others along by, is built after that, and nobody writes a
// further version before it is there (setVersions).
const (
	versionStep      = 57
	versionIndexStep = 59
)

// VersionStep is the version of Keep's schema a server has to know before a title gets a
// further version.
const VersionStep = versionIndexStep

func init() {
	store.Register("keep", versionStep, `
ALTER TABLE keep_titles ADD COLUMN version_of INTEGER REFERENCES keep_titles(id) ON DELETE CASCADE;
ALTER TABLE keep_titles ADD COLUMN has_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE keep_titles ADD COLUMN versions_set INTEGER NOT NULL DEFAULT 0;`)
	store.Register("keep", versionIndexStep, `CREATE INDEX keep_titles_version ON keep_titles(version_of) WHERE version_of IS NOT NULL;`)
}

// titleSQL is the first row of the title whose row an expression names.
func titleSQL(keep string) string {
	return `(SELECT COALESCE(vt.version_of,vt.id) FROM keep_titles vt WHERE vt.id=` + keep + `)`
}
