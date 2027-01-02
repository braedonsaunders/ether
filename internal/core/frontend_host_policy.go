package core

// FrontendHostPolicy contains host integration choices supplied by a frontend.
// Protocol names select wiring only; shared services consume these options.
type FrontendHostPolicy struct {
	// AutomaticSubtitleSelection declares server-side selection of newly attached tracks.
	AutomaticSubtitleSelection bool
	ProfileQualityEvaluation   bool
	InferBuffering             bool
	PlaybackTelemetry          bool
	LegacySessionIdentity      bool
	ProbeLiveInput             bool
	BestEffortLiveStart        bool
	PublicContentTags          bool

	ExternalIdentity           bool
	NativePlaybackCapabilities bool
	NativeClientFamilies       bool
	LandscapeThumb             bool
	// UntimedEventPosters leaves the time off the poster of a live event. The app
	// writes it itself, in the time zone of the device.
	UntimedEventPosters bool
	SpikeExperience     bool
	MainListener        bool
	PublicURL           bool
	SharedPrefix        string
	PasswordConnect     bool
}
