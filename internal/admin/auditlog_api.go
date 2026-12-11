package admin

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/auditlog"
)

type auditlogKey struct{}

type auditNote struct {
	target  string
	details json.RawMessage
}

func setAuditNote(r *http.Request, target string, details any) {
	note, _ := r.Context().Value(auditlogKey{}).(*auditNote)
	if note == nil {
		return
	}
	note.target = target
	if details != nil {
		if raw, err := json.Marshal(details); err == nil {
			note.details = raw
		}
	}
}

func auditlogMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// recordConsoleChange stores one owner change in the audit log. Bodies are
// never read. Only the registered pattern, explicit safe metadata, and result are kept.
func (h *Handler) recordConsoleChange(r *http.Request, status int, note *auditNote) {
	if status == 0 {
		status = http.StatusOK
	}
	access, _ := RequestAccess(r.Context())
	entry, ok := auditlog.ConsoleEntry(auditlog.ConsoleRequest{
		Method:  r.Method,
		Pattern: r.Pattern,
		Path:    r.URL.Path,
		Status:  status,
		ActorID: access.OwnerID,
	})
	if !ok {
		return
	}
	if access.Admins {
		entry.Actor = access.AdminsName
		entry.ActorID = access.AdministratorID
	}
	if note != nil {
		if note.target != "" {
			entry.Target = note.target
		}
		if len(note.details) > 0 {
			entry.Details = note.details
		}
	}
	h.deps.AuditLog.Record(entry)
}

// auditCategories reads category=a,b and repeated category params.
func auditCategories(values []string) []string {
	var out []string
	for _, v := range values {
		out = append(out, strings.Split(v, ",")...)
	}
	return out
}

// handleAuditLog serves GET /api/audit-log?q=&category=a,b&before=&limit=.
func (h *Handler) handleAuditLog(w http.ResponseWriter, r *http.Request) {
	if h.deps.AuditLog == nil {
		writeJSON(w, http.StatusOK, auditlog.Page{Entries: []auditlog.Entry{}, Categories: []auditlog.CategoryCount{}})
		return
	}
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	page, err := h.deps.AuditLog.List(r.Context(), auditlog.Query{
		Q:          q.Get("q"),
		Categories: auditCategories(q["category"]),
		Before:     before,
		Limit:      limit,
	})
	if err != nil {
		h.log.WarnContext(r.Context(), "auditlog: list", "err", err)
		writeError(w, http.StatusInternalServerError, "auditlog_unavailable", "The audit log couldn't be read.")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// problems hands the Problems routes to the problems service.
func (h *Handler) problems(w http.ResponseWriter, r *http.Request) {
	if h.deps.Problems != nil {
		h.deps.Problems.ServeHTTP(w, r)
		return
	}
	switch r.Pattern {
	case "GET /api/problems":
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "counts": map[string]int{"open": 0, "resolved": 0}})
	case "GET /api/problems/summary":
		writeJSON(w, http.StatusOK, map[string]int{"open": 0, "critical": 0})
	default:
		writeError(w, http.StatusNotFound, "not_found", "Problem not found")
	}
}
