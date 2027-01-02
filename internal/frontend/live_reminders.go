package frontend

import (
	"context"
	"time"
)

type LiveReminderPreferences struct {
	LeadMinutes int    `json:"leadMinutes"`
	Mode        string `json:"mode"`
}

type LiveReminderService interface {
	LiveReminders(context.Context, *Viewer, ReminderRequest) (ReminderResult, error)
}

type ReminderRequest struct {
	Action, Device, ID, ProgrammeID, Mode, Answer string
	From, Until                                   time.Time
	LeadMinutes                                   int
	Revision                                      int64
}

type ReminderResult struct {
	Code, ChannelID string
	Revision        int64
	Now, Next       time.Time
	Preferences     LiveReminderPreferences
	ProgrammeIDs    []string
	Mark            ReminderMark
	Items           []ReminderItem
}

type ReminderMark struct {
	ID          string    `json:"id"`
	ProgrammeID string    `json:"programmeId"`
	ChannelID   string    `json:"channelId"`
	StartsAt    time.Time `json:"startsAt"`
	EndsAt      time.Time `json:"endsAt"`
	Mode        string    `json:"mode"`
}

type ReminderItem struct {
	ID            string    `json:"id"`
	Revision      int64     `json:"revision"`
	ProgrammeID   string    `json:"programmeId"`
	ChannelID     string    `json:"channelId"`
	ChannelName   string    `json:"channelName"`
	ChannelNumber string    `json:"channelNumber"`
	Title         string    `json:"title"`
	StartsAt      time.Time `json:"startsAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
	Mode          string    `json:"mode"`
	Uncertain     bool      `json:"uncertain,omitempty"`
}
