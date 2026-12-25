package admin

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// The owner's routes for backing up a debrid account and putting back what
// is missing. Nothing here removes anything from an account.

func (h *Handler) debridAccountRoutes(api func(string, http.HandlerFunc)) {
	api("GET /api/debrid/accounts", h.debridAccounts(h.handleDebridAccounts))
	api("GET /api/debrid/backups", h.debridAccounts(h.handleAccountBackups))
	api("POST /api/debrid/backups", h.debridAccounts(h.handleAccountBackup))
	api("POST /api/debrid/backups/import", h.debridAccounts(h.handleAccountBackupImport))
	api("GET /api/debrid/backups/{id}", h.debridAccounts(h.handleAccountBackupFile))
	api("POST /api/debrid/backups/{id}/plan", withAuditOperation(auditlog.ConsolePreview, h.debridAccounts(h.handleAccountRestorePlan)))
	api("GET /api/debrid/restore", h.debridAccounts(h.handleAccountRestoreStatus))
	api("GET /api/debrid/restore/rows", h.debridAccounts(h.handleAccountRestoreRows))
	api("POST /api/debrid/restore", h.debridAccounts(h.handleAccountRestoreStart))
	api("POST /api/debrid/restore/stop", h.debridAccounts(h.handleAccountRestoreStop))
}

var errAccountRequest = errors.New("invalid account request")

// accountErrors says what an error means to the owner. The first match
// counts. Any other has no text of its own and is logged.
var accountErrors = []struct {
	err        error
	status     int
	code, text string
}{
	{errAccountRequest, http.StatusBadRequest, "invalid_request", "Invalid account or parameters."},
	{ErrAccountBackupsFull, http.StatusConflict, "backups_full", "There is no room for another backup. Backups are removed after 7 days, those taken before a removal after 90."},
	{errAccountRows, http.StatusConflict, "too_many_items", "There are more than 16,000 torrents, which is more than a backup can hold. Nothing was stored."},
	{errAccountPlans, http.StatusConflict, "too_many_plans", "Too many plans are open. Use one of them, or try again in a few minutes."},
	{errAccountFile, http.StatusBadRequest, "invalid_backup", "This is not a backup that can be read. It must be a JSON list whose rows have a filename and a hash."},
	{errNoBackup, http.StatusNotFound, "not_found", "That backup is not on this server."},
	{errBackupDir, http.StatusInternalServerError, "backups_unreadable", "The server cannot read its folder of backups. The server's log says why."},
	{errRestoreRunning, http.StatusConflict, "restore_running", "A restore is running on this server. Wait until it ends, or stop it."},
	{errRestoreChoice, http.StatusBadRequest, "invalid_choice", "Choose rows of the plan that can be put back. To go on with a restore, send no rows."},
	{errRestorePlan, http.StatusGone, "plan_expired", "This plan has expired or was used. Make a new one."},
	{errRestoreIdle, http.StatusConflict, "nothing_changes", "The rows that are left have not changed for hours, so the restore ended. What was put back stays."},
	{errRestoreCrashed, http.StatusInternalServerError, "restore_crashed", "The restore ended unexpectedly. The server's log says why. Make a new plan to put back the rest."},
	{errRestoreUnmarked, http.StatusInternalServerError, "not_noted", "The server could not note the restore in its data directory, so it did not start."},
	{errRestoreUnrecorded, http.StatusInternalServerError, "not_recorded", "A change to the account could not be written to the audit log, so the restore ended before the next one."},
	{errServerStopping, http.StatusServiceUnavailable, "stopping", "The server is stopping."},
	{debrid.ErrKeepAddsOff, http.StatusConflict, "adds_off", "Ether may not add torrents to this account by itself yet, so nothing can be put back. Backups work, and they can be put back once it may."},
	{debrid.ErrRestoreDownloads, http.StatusConflict, "downloads_need_agreement", "This service downloads what it no longer has in its cache. Downloads are off on this server, so the restore needs your agreement to them."},
	{debrid.ErrRestoreAccount, http.StatusConflict, "account_changed", "The account changed since the plan was made. Make a new plan."},
	{debrid.ErrRestoreCluster, http.StatusConflict, "cluster", "A restore is not available in a cluster. Backups stay on the server that took them."},
	{debrid.ErrRestoreListing, http.StatusConflict, "not_supported", "This service does not list everything the account holds, so Ether cannot tell what is missing."},
	{debrid.ErrKeepUnmeasured, http.StatusConflict, "not_supported", "Ether cannot put torrents back on this service yet."},
	{debrid.ErrAccountAmbiguous, http.StatusConflict, "same_id", "Two accounts have the same id, so Ether cannot tell which one is meant. Change one of them in the settings."},
	{debrid.ErrNoProvider, http.StatusNotFound, "account_not_found", "This account is not set up or not switched on."},
	{debrid.ErrUnsupported, http.StatusConflict, "not_supported", "This service has no list of torrents that can be backed up."},
	{debrid.ErrAuth, http.StatusBadGateway, "sign_in", "The service refused the account's key."},
	{debrid.ErrListIncomplete, http.StatusBadGateway, "account_unreadable", "The account's list could not be read whole. Nothing was changed."},
	{debrid.ErrRestoreUnavailable, http.StatusServiceUnavailable, "unavailable", "The restore cannot run now. Try again shortly."},
}

// accountProblem is an error as the owner is told of it.
type accountProblem struct {
	status  int
	Code    string `json:"code"`
	Message string `json:"message"`
	after   time.Duration
}

func problemOf(err error) *accountProblem {
	if err == nil {
		return nil
	}
	now := time.Now()
	if at, passes := debrid.RestoreGoesOn(err, now); passes {
		after := max(at.Sub(now), time.Second)
		return &accountProblem{http.StatusServiceUnavailable, "account_busy", "The account is in use or paused, or the service did not answer in time. Try again shortly.", after}
	}
	for _, e := range accountErrors {
		if errors.Is(err, e.err) {
			return &accountProblem{status: e.status, Code: e.code, Message: e.text}
		}
	}
	return &accountProblem{status: http.StatusInternalServerError, Code: "account_failed", Message: "This could not be done. The server's log says why."}
}

func (h *Handler) writeAccountError(w http.ResponseWriter, r *http.Request, err error) {
	p := problemOf(err)
	if p.status == http.StatusInternalServerError {
		h.log.WarnContext(r.Context(), "Debrid account request failed", "component", "admin", "err", err)
	}
	if p.after > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(p.after.Seconds()))))
	}
	writeError(w, p.status, p.Code, p.Message)
}

// debridAccounts admits the signed-in owner only, before a body is read. An
// owner API token is refused: a backup is an export of the account.
func (h *Handler) debridAccounts(next func(http.ResponseWriter, *http.Request, *DebridAccounts)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := backupOwner(r.Context()); err != nil {
			writeError(w, http.StatusForbidden, "owner_required", "Sign in as the owner to back up or restore a debrid account.")
			return
		}
		if h.deps.DebridAccounts == nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "Debrid accounts are not available on this server.")
			return
		}
		next(w, r, h.deps.DebridAccounts)
	}
}

// readAccount reads a body that names an account in use.
func (d *DebridAccounts) readAccount(r *http.Request) (id, name string, err error) {
	var in struct {
		Account string `json:"account"`
	}
	if decodeJSON(r, &in) != nil || in.Account == "" {
		return "", "", errAccountRequest
	}
	if name = d.accountName(in.Account); name == "" {
		return "", "", debrid.ErrNoProvider
	}
	return in.Account, name, nil
}

func (h *Handler) handleDebridAccounts(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	type account struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Service string `json:"service"`
		// Set when it is not possible, with the reason.
		NoBackup  *accountProblem `json:"noBackup,omitempty"`
		NoRestore *accountProblem `json:"noRestore,omitempty"`
	}
	out := []account{}
	for _, a := range d.accounts.Accounts() {
		out = append(out, account{a.ID, a.Name, a.Kind, problemOf(d.accounts.CanList(a.ID)), problemOf(d.accounts.RestoreReady(a.ID))})
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

type accountBackupView struct {
	ID string `json:"id"`
	// Reason: manual, import for an uploaded file, or pre-delete.
	Reason    string    `json:"reason"`
	Complete  bool      `json:"complete"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func backupView(b AccountBackupInfo) accountBackupView {
	keep, _, _ := backupLimits(b.Reason)
	return accountBackupView{b.ID, b.Reason, b.OK, b.Created, b.Created.Add(keep)}
}

func (h *Handler) handleAccountBackups(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	list, err := d.backups.List(r.Context())
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	out := make([]accountBackupView, len(list))
	for i, b := range list {
		out[i] = backupView(b)
	}
	writeJSON(w, http.StatusOK, map[string]any{"backups": out})
}

// handleAccountBackup reads the account once, for at most the time a reading
// of Keep may take, so the request waits for it.
func (h *Handler) handleAccountBackup(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	account, name, err := d.readAccount(r)
	if err == nil {
		err = d.accounts.CanList(account)
	}
	var id string
	var items int
	if err == nil {
		setAuditNote(r, name, nil)
		id, items, err = d.backups.Take(r.Context(), account, "manual")
	}
	h.writeNewBackup(w, r, id, items, err)
}

func (h *Handler) handleAccountBackupImport(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAccountBytes))
	if err != nil {
		if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "backup_size", "The file is too large.")
			return
		}
		h.writeAccountError(w, r, errAccountRequest)
		return
	}
	id, items, err := d.backups.Import(r.Context(), data)
	h.writeNewBackup(w, r, id, items, err)
}

func (h *Handler) writeNewBackup(w http.ResponseWriter, r *http.Request, id string, items int, err error) {
	info, ok := backupInfo(id)
	if err == nil && !ok {
		err = errAccountFile
	}
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		accountBackupView
		Items int `json:"items"`
	}{backupView(info), items})
}

func (h *Handler) handleAccountBackupFile(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	id := r.PathValue("id")
	data, err := d.backups.Download(r.Context(), id)
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.json"`)
	_, _ = w.Write(data)
}

type accountRowView struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Hash  string `json:"hash"`
	// Action is what the plan would do, Outcome what became of a chosen row.
	Action    string `json:"action"`
	CanChoose bool   `json:"canChoose"`
	Outcome   string `json:"outcome,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// restorePending is the outcome of a chosen row the restore has not decided.
const restorePending = "pending"

func restoreRowView(row restoreRow) accountRowView {
	reason := logredact.String(strings.ReplaceAll(row.Reason, "debrid: ", ""))
	return accountRowView{row.index, row.Filename, row.Hash, row.Action, row.canChoose(), restoreOutcomeView(row.Outcome), reason}
}

func restoreOutcomeView(outcome string) string {
	if outcome == string(debrid.RestoreSkipped) {
		return restorePending
	}
	return outcome
}

// handleAccountRestorePlan reads the account once, like a backup.
func (h *Handler) handleAccountRestorePlan(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	id := r.PathValue("id")
	account, _, err := d.readAccount(r)
	var plan AccountRestorePlan
	var expires time.Time
	var noRestore error
	if err == nil {
		plan, expires, noRestore, err = d.Plan(r.Context(), id, account)
	}
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	rows, actions := make([]accountRowView, len(plan.Rows)), map[string]int{}
	for i, row := range plan.Rows {
		rows[i] = restoreRowView(restoreRow{i, row})
		actions[row.Action]++
	}
	out := map[string]any{"account": account, "backup": id, "rows": rows, "actions": actions, "mayDownload": plan.MayDownload,
		"needsAgreement": d.accounts.RestoreNeedsAgreement(account)}
	if p := problemOf(noRestore); p != nil {
		out["noRestore"] = p
	} else if plan.Token != "" {
		out["token"], out["expiresAt"] = plan.Token, expires.UTC()
	}
	writeJSON(w, http.StatusOK, out)
}

type accountRestoreView struct {
	State       restoreState `json:"state"`
	Account     string       `json:"account,omitempty"`
	AccountName string       `json:"accountName,omitempty"`
	StartedAt   time.Time    `json:"startedAt,omitzero"`
	EndedAt     time.Time    `json:"endedAt,omitzero"`
	// GoesOnAt is when a waiting restore runs again.
	GoesOnAt time.Time `json:"goesOnAt,omitzero"`
	Chosen   int       `json:"chosen,omitempty"`
	// Sent counts adds that left, without those that ended with an answer about
	// the account. Remaining rows are not decided. Both are
	// there only when they are known.
	Sent      *int           `json:"sent,omitempty"`
	Remaining *int           `json:"remaining,omitempty"`
	Outcomes  map[string]int `json:"outcomes,omitempty"`
	// Token goes on with a restore that ended with rows left.
	Token     string          `json:"token,omitempty"`
	ExpiresAt time.Time       `json:"expiresAt,omitzero"`
	Error     *accountProblem `json:"error,omitempty"`
	// NotRecorded is the row whose change is missing in the audit log.
	NotRecorded *accountRowView `json:"notRecorded,omitempty"`
	Message     string          `json:"message,omitempty"`
}

func restoreView(s restoreStatus) accountRestoreView {
	out := accountRestoreView{State: s.state, Account: s.provider, AccountName: s.account, StartedAt: s.started.UTC(), EndedAt: s.ended.UTC(),
		GoesOnAt: s.goesOn.UTC(), Chosen: s.chosen, Token: s.token, ExpiresAt: s.expires.UTC(), Error: problemOf(s.err)}
	switch s.state {
	case restoreNone:
		out.Message = "No restore is running, and none has run since the server started."
	case restoreInterrupted:
		out.Message = "The server ended while this restore ran, and it does not go on by itself. The audit log lists what was recorded; the last request before the end may be missing. Make a new plan to put back the rest."
	}
	if p := out.Error; p != nil && p.Code == "account_failed" {
		p.Message = "The restore ended with an error. The rows that are left say why."
	}
	if s.counted {
		out.Sent, out.Remaining, out.Outcomes = &s.sent, &s.remaining, map[string]int{}
		for outcome, n := range s.outcomes {
			out.Outcomes[restoreOutcomeView(outcome)] += n
		}
	}
	if s.unrecorded != nil {
		row := restoreRowView(*s.unrecorded)
		out.NotRecorded = &row
	}
	return out
}

func (h *Handler) handleAccountRestoreStatus(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	writeJSON(w, http.StatusOK, restoreView(d.Status()))
}

const (
	restoreRowsPage = 500
	restoreRowsMax  = 2000
)

// handleAccountRestoreRows lists the chosen rows, a page at a time.
func (h *Handler) handleAccountRestoreRows(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	after, limit := -1, restoreRowsPage
	for name, into := range map[string]*int{"after": &after, "limit": &limit} {
		if raw := r.URL.Query().Get(name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || name == "limit" && (n < 1 || n > restoreRowsMax) {
				h.writeAccountError(w, r, errAccountRequest)
				return
			}
			*into = n
		}
	}
	page, more := d.Rows(after, limit)
	rows := make([]accountRowView, len(page))
	for i, row := range page {
		rows[i] = restoreRowView(row)
	}
	out := map[string]any{"rows": rows}
	if more {
		out["next"] = rows[len(rows)-1].Index
	}
	writeJSON(w, http.StatusOK, out)
}

// rowIndexes is a list of whole numbers. A null is none: JSON would take it
// for row 0 in the list, and for no choice in place of it.
type rowIndexes []int

func (x *rowIndexes) UnmarshalJSON(data []byte) error {
	var rows []*int
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}
	if rows == nil || slices.Contains(rows, nil) {
		return errAccountRequest
	}
	*x = make([]int, len(rows))
	for i, row := range rows {
		(*x)[i] = *row
	}
	return nil
}

func (h *Handler) handleAccountRestoreStart(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	var in struct {
		Token          string     `json:"token"`
		Rows           rowIndexes `json:"rows"`
		AllowDownloads bool       `json:"allowDownloads"`
	}
	if decodeJSON(r, &in) != nil || in.Token == "" {
		h.writeAccountError(w, r, errAccountRequest)
		return
	}
	run, err := d.Start(r.Context(), in.Token, AccountRestoreChoice{Rows: in.Rows, MayDownload: in.AllowDownloads})
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	setAuditNote(r, run.account, map[string]any{"rows": run.remaining, "allowDownloads": run.mayDownload})
	writeJSON(w, http.StatusAccepted, restoreView(run))
}

func (h *Handler) handleAccountRestoreStop(w http.ResponseWriter, _ *http.Request, d *DebridAccounts) {
	writeJSON(w, http.StatusOK, restoreView(d.Stop()))
}

// describeAccountOperation adds the summary and the body of these routes to
// the OpenAPI document.
func describeAccountOperation(method, pattern string, operation map[string]any) {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	account := map[string]any{"account": text("An id of GET /ether/api/debrid/accounts.")}
	var schema map[string]any
	object := func(required string, properties map[string]any) {
		schema = map[string]any{"type": "object", "required": []string{required}, "properties": properties, "additionalProperties": false}
	}
	var summary string
	switch method + " " + pattern {
	case "GET /api/debrid/accounts":
		summary = "List the debrid accounts and why one cannot be backed up or restored"
	case "GET /api/debrid/backups":
		summary = "List the account backups"
	case "POST /api/debrid/backups":
		summary = "Back up what a debrid account holds"
		object("account", account)
	case "POST /api/debrid/backups/import":
		summary = "Store a backup made elsewhere"
		row := map[string]any{"type": "object", "required": []string{"hash"}, "properties": map[string]any{"filename": text("A name to show."), "hash": text("The v1 info hash, 40 hex digits.")}}
		schema = map[string]any{"type": "array", "items": row}
	case "GET /api/debrid/backups/{id}":
		summary = "Download a backup"
	case "POST /api/debrid/backups/{id}/plan":
		summary = "Say what putting a backup back would do. Nothing is sent to the account"
		object("account", account)
	case "GET /api/debrid/restore":
		summary = "Follow the restore"
	case "GET /api/debrid/restore/rows":
		summary = "List what became of the chosen rows"
		integer := map[string]string{"type": "integer"}
		operation["parameters"] = []map[string]any{{"in": "query", "name": "after", "schema": integer}, {"in": "query", "name": "limit", "schema": integer}}
	case "POST /api/debrid/restore":
		summary = "Put back the chosen rows of a plan, or go on with a restore that ended early"
		object("token", map[string]any{"token": text("From the plan, or from GET /ether/api/debrid/restore to go on."),
			"rows":           map[string]any{"type": "array", "items": map[string]string{"type": "integer"}, "description": "Rows of the plan, by index. Leave it out to go on."},
			"allowDownloads": map[string]any{"type": "boolean", "description": "Agree that this restore may start downloads."}})
	case "POST /api/debrid/restore/stop":
		summary = "Stop the restore. What was put back stays"
	default:
		return
	}
	operation["summary"] = summary
	if schema != nil {
		operation["requestBody"] = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": schema}}}
	}
}
