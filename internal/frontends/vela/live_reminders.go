package vela

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"golang.org/x/text/language"
)

func reminderRequest(w http.ResponseWriter, r *http.Request) (frontend.ReminderRequest, bool) {
	q := frontend.ReminderRequest{Device: requestDevice(r).ID, ProgrammeID: r.PathValue("programmeId"), ID: r.PathValue("id")}
	switch r.Method {
	case "GET", "HEAD":
		q.Action = "list"
		from, e1 := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		until, e2 := time.Parse(time.RFC3339, r.URL.Query().Get("until"))
		q.From, q.Until = from, until
		return q, e1 == nil && e2 == nil && until.After(from)
	case "DELETE":
		q.Action = "delete"
		return q, true
	}
	var b *struct {
		Mode        *string
		LeadMinutes *int
		Answer      string
		Revision    int64
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	err := dec.Decode(&b)
	if err == io.EOF && r.Method == "PUT" {
		q.Action = "put"
		return q, true
	}
	if err != nil || b == nil || dec.Decode(new(any)) != io.EOF {
		return q, false
	}
	if b.Mode != nil {
		q.Mode = *b.Mode
		if q.Mode != "ask" && q.Mode != "switch" {
			return q, false
		}
	}
	switch r.Method {
	case "PATCH":
		q.Action = "patch"
		if b.LeadMinutes != nil {
			q.LeadMinutes = *b.LeadMinutes
			switch q.LeadMinutes {
			case 1, 2, 5, 10:
			default:
				return q, false
			}
		}
		return q, b.LeadMinutes != nil || b.Mode != nil
	case "PUT":
		q.Action = "put"
		return q, b.LeadMinutes == nil
	default:
		q.Action, q.Answer, q.Revision = "answer", b.Answer, b.Revision
		return q, (q.Answer == "watch" || q.Answer == "dismiss") && q.Revision > 0 && q.Revision < 1<<53
	}
}

func (i *instance) liveReminders(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	svc, ok := i.host.LiveTV.(frontend.LiveReminderService)
	if !ok || !i.liveTVAvailable(r.Context(), v) {
		i.unavailable(w, r)
		return
	}
	q, ok := reminderRequest(w, r)
	if !ok {
		_, locale := language.MatchStrings(downloadLocaleMatcher, requestDevice(r).Language)
		problemMessage(w, 400, "request", "invalid_request", reminderMessages["invalid_request"][locale])
		return
	}
	result, err := svc.LiveReminders(r.Context(), v, q)
	if err != nil {
		fail(w, err, r)
		return
	}
	out := object{"revision": result.Revision}
	if code := result.Code; code != "" {
		_, locale := language.MatchStrings(downloadLocaleMatcher, requestDevice(r).Language)
		message := reminderMessages[code][locale]
		switch code {
		case "reminder_stale":
			out = reminderSnapshot(result, locale)
			out["error"] = object{"class": "conflict", "code": code, "message": message, "retry": object{"allowed": false}}
			send(w, 409, out)
		case "reminder_unavailable":
			problemMessage(w, 404, "not-found", code, message)
		default:
			problemMessage(w, 409, "conflict", code, message)
		}
		return
	}
	switch q.Action {
	case "list":
		if result.ProgrammeIDs == nil {
			result.ProgrammeIDs = []string{}
		}
		out["now"], out["programmeIds"] = result.Now, result.ProgrammeIDs
		fallthrough
	case "patch":
		out["preferences"] = result.Preferences
	case "put":
		out["mark"] = result.Mark
	case "delete":
		out["programmeId"] = q.ProgrammeID
	case "answer":
		out["id"], out["answer"], out["channelId"] = q.ID, q.Answer, result.ChannelID
	}
	send(w, 200, out)
}

func reminderSnapshot(result frontend.ReminderResult, locale int) object {
	if result.Items == nil {
		result.Items = []frontend.ReminderItem{}
	}
	for n := range result.Items {
		item := &result.Items[n]
		if item.Uncertain || item.Title == "" {
			item.Title = reminderMessages["programme"][locale]
		}
	}
	return object{"type": "reminder", "revision": result.Revision, "now": result.Now, "items": result.Items}
}
