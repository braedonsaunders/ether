package core

// SourceUnavailableError is ErrSourceUnavailable with the reason, for the
// owner's log and the play's Timeline. Reason is a fixed text: it must not
// carry addresses, keys or another program's words. Viewers see neither.
type SourceUnavailableError struct{ Reason string }

func (e *SourceUnavailableError) Error() string {
	return ErrSourceUnavailable.Error() + ": " + e.Reason
}

func (e *SourceUnavailableError) Unwrap() error { return ErrSourceUnavailable }

// SourceUnavailable reports a source that cannot be used now, and why.
func SourceUnavailable(reason string) error { return &SourceUnavailableError{reason} }
