package frontend

import "context"

// FilmPlan is the part of a sealed film record that only the adapter which
// saved it understands.
// Part is a local URL path. No account token, input URL or media is saved.
type FilmPlan struct {
	StreamToken, ReadToken           string
	Subtitle                         int
	ManualSubtitle, SubtitleSet, MDE bool
	Part, Selector                   string
	Media                            int64
}

// Film describes an existing play. Looking one up never starts anything.
type Film struct {
	FilmPlan
	ID, PlaybackID, ClientID, Alias, Release string
	ViewerID                                 int64
	Item                                     RatingKey
	Format                                   StreamFormat
	Caps                                     ClientCaps
	Options                                  DecideOptions
	Request                                  HLSRequest
}

// Films keeps an adapter's film so another server can carry it on. Resume
// requires the same authorized opening even when the client chooses the public ID again.
type Films interface {
	SaveFilm(context.Context, string, string, FilmPlan, HLSRequest, HLSSession) error
	Film(context.Context, string, int64, string, string, string) (Film, error)
	ResumeFilm(context.Context, SessionAccess, Film, string, int64) (*PlaySession, error)
	FilmHere(context.Context, string, string) (managed, readable bool)
}
