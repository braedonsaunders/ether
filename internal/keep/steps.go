package keep

import "github.com/braedonsaunders/ether/internal/store"

// The steps of Keep's schema after saidAtStep: one number for each group of changes that ships
// as one. A server says only which step is its highest (Node.Migrations), so the numbers rise in
// the order in which the groups ship, and a step holds all that its group needs. The names in the
// other files, as walkStep or RefusedStep, say what of a group somebody asks for. Whoever changes
// the order changes the numbers here, and nothing else.
const (
	searchesStep = 64 // searches of many titles, refused copies, what a job waits for, NZBs of seasons
)

func init() {
	store.Register("keep", searchesStep, refusedColumns+walkTables+seasonCountsColumn+waitNeedColumns+othersUntilColumn)
}

// Reserved for jobs that wait for an account or another version.
const lineSQL = `status='waiting' AND park='' AND selection_stop='' AND wait_account_fp<>'' AND outcome IN ('waiting','waited-too-long') AND kind IN ('add','retry') AND wait_need<>''`

const waitNeedColumns = `
ALTER TABLE keep_jobs ADD COLUMN wait_need TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_jobs ADD COLUMN wait_skip TEXT NOT NULL DEFAULT '';
CREATE INDEX keep_jobs_line ON keep_jobs(rank,wait_need,wait_skip,waiting_since,id) WHERE ` + lineSQL + `;`

const othersUntilColumn = `
ALTER TABLE keep_jobs ADD COLUMN others_until BIGINT NOT NULL DEFAULT 0;`
