package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// KeepResume describes a selection left open by a Keep add.
type KeepResume struct {
	Sent                          *bool // set when a selection passes the last wire check
	ClaimID, CredentialFP, ItemID string
	Release                       core.Release
	Title                         *core.Title // as KeepAdd.Title
	SelectCount                   int
	AllowDownload                 func() bool
	Content                       func(context.Context) (KeepContent, error) // as KeepAdd.Content
	AuthorizeSelect               func(context.Context, KeepSelection) error
}

// CanResumeKeepSelection reports whether the selection of item's files may
// be sent now: this installation's claim c, as reconciliation read it, says
// the add created the item, and the rule for a request that can start a
// download allows it (keepMayLeave). ResumeKeepSelection checks both again.
func (s *Service) CanResumeKeepSelection(c KeepClaim, item, hash string, known KeepContent, downloads bool) bool {
	var off error
	if !downloads {
		off = errKeepDownloadOff
	}
	return s.keepSelectable(c, item) && keepMayLeave(s.keepAdds.enabled(config.DebridRealDebrid), strings.ToLower(hash), known, false, off) == nil
}

func (s *Service) keepSelectable(c KeepClaim, item string) bool {
	return s.opts.InstallID != "" && c.InstallID == s.opts.InstallID &&
		c.Lane == "keep-add" && c.State == claimAcked && c.Origin == originCreated && c.Proof == proofStrong && c.ItemKind == itemTorrent && item != "" && c.ItemID == item
}

var (
	errKeepNoSelection = errors.New("debrid: no selectable file")
	errKeepDownloadOff = errors.New("debrid: download permission unavailable")
	errKeepDead        = errors.New("debrid: the content is recorded as dead")
	// errKeepPrivate: private content is never downloaded unattended.
	errKeepPrivate = fmt.Errorf("debrid: the content is private: %w", errKeepDownloadOff)
	// errKeepPrivateSelect: private content on an account that serves a
	// torrent only once its files are selected. No add is sent.
	errKeepPrivateSelect = fmt.Errorf("debrid: private content needs a file selection on this account: %w", core.ErrPrivateUncached)
	// errKeepTrialStays: with downloads off, a file selection of an uncached
	// torrent would start a download that nothing removes.
	errKeepTrialStays = errors.New("debrid: downloads and the removal of uncached torrents are off")
)

// KeepStopTrial is the reason a title waits for errKeepTrialStays.
const KeepStopTrial = "cached only without removal of uncached torrents"

// KeepTrialStays reports a Keep add not sent, or a selection stopped,
// because the server allows no download and would not remove the torrent
// if it turned out not to be cached.
func KeepTrialStays(err error) bool { return errors.Is(err, errKeepTrialStays) }

// KeepSelectionStop returns a safe reason for a passive wait. Other
// errors can be retried, respecting the provider's deadline.
func KeepSelectionStop(err error, sent bool) string {
	switch {
	case sent && errors.Is(err, ErrAuth):
		return "permission denied"
	case errors.Is(err, ErrKeepAddsOff):
		return "adds disabled"
	case errors.Is(err, errKeepTrialStays):
		return KeepStopTrial
	case errors.Is(err, errKeepPrivate):
		return "a private item on the account waits for a file selection"
	case errors.Is(err, errKeepDownloadOff):
		return "download permission unavailable"
	case errors.Is(err, ErrNoProvider):
		return "account unavailable"
	case errors.Is(err, errKeepClaimOther), errors.Is(err, errKeepSelectOwner):
		return "creation or item identity not confirmed"
	case errors.Is(err, errKeepNoSelection), errors.Is(err, ErrBlockedFile):
		return "no selectable file"
	case errors.Is(err, ErrKeepInvalid):
		return "invalid selection"
	}
	return ""
}

// keepChoiceRefused is why the choice of a file of a waiting item failed
// with err. A list of files Keep's chooser refuses proves the item holds
// other content: the add has failed (KeepContentRefused) and there is no
// selection to wait for. An incomplete list proves nothing, so the selection
// stops and waits. A file the provider is remembered to block is the
// provider's answer, not the chooser's.
func keepChoiceRefused(files []File, err error) error {
	switch {
	case errors.Is(err, ErrBlockedFile):
		return err
	case len(files) == 0:
		return errKeepNoSelection
	}
	return errKeepNotChosen
}

// KeepContentRefused reports that a resumed selection can never be of use:
// Keep's chooser refused the item's own files, or the content is recorded
// as dead. A provider's refusal of the selection and a missing permission
// are never this.
func KeepContentRefused(err error) bool {
	return errors.Is(err, errKeepNotChosen) || errors.Is(err, errKeepDead)
}

// ResumeKeepSelection sends only a missing file selection. Reconciliation
// can follow another installation's claim, but only the creating installation
// may select. The caller records each attempt before it leaves.
func (s *Service) ResumeKeepSelection(ctx context.Context, providerID string, q KeepResume) error {
	const kind = config.DebridRealDebrid
	if !s.keepAdds.enabled(kind) {
		return ErrKeepAddsOff
	}
	work, end, ok := s.startWork(ctx)
	if !ok {
		return errKeepClosed
	}
	defer end()
	// Keep the job's cancellation and deadline as well as Close's.
	ctx, cancel := context.WithTimeout(ctx, core.DebridProviderTimeout)
	defer cancel()
	stop := context.AfterFunc(work, cancel)
	defer stop()

	hash := strings.ToLower(q.Release.InfoHash)
	if core.ExplicitPlay(ctx) || q.AuthorizeSelect == nil || q.SelectCount < 0 || q.SelectCount >= keepSelectCap || !isInfoHashV1(hash) {
		return ErrKeepInvalid
	}
	e := s.entryByID(providerID)
	if e == nil || e.config().Kind != kind || e.accountFP() != q.CredentialFP {
		return ErrNoProvider
	}
	p, ok := e.p.(*realDebrid)
	if !ok || !keepAddressable(p, q.ItemID) || len(q.ItemID) > 256 {
		return ErrKeepInvalid
	}
	c, found, err := s.ReadKeepClaim(ctx, q.ClaimID, s.opts.InstallID, providerID, q.CredentialFP, hash)
	if err != nil {
		return err
	}
	if !found || !s.keepSelectable(c, q.ItemID) {
		return errKeepSelectOwner
	}
	t := newKeepTicket(providerID, q.CredentialFP, hash, e.api, false)
	t.private, t.content = q.Release.Private, q.Content
	t.allow = func() bool { return q.AllowDownload != nil && q.AllowDownload() }
	t.class, t.sw, t.waiting = kind, &s.keepAdds, e.playWaiting
	t.closing = s.keepEntryClosing(providerID, e)
	t.slot, t.resumeItem, t.selects, t.authorizeSelect = keepSlotSpent, c.ItemID, q.SelectCount, q.AuthorizeSelect
	ctx = context.WithValue(core.WithKeepAdd(keepOwnLane(ctx)), keepTicketKey{}, t)
	if err := t.localChecks(ctx); err != nil {
		return err
	}
	if err := e.blocked(s.now()); err != nil {
		return err
	}
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	info, err := p.addedInfo(ctx, c.ItemID, hash)
	if err != nil {
		return e.withCooldown(err)
	}
	switch classifyKeepRow(rdListItem{Status: info.Status}) {
	case ObservedTransfer, ObservedFinished:
		return nil // the owner already selected files
	case ObservedAwaitSelection:
	default:
		return errKeepSelectOwner
	}
	files := rdFiles(info)
	chosen, err := KeepChoose(files, q.Release, q.Title)
	if err != nil {
		return fmt.Errorf("%w: %w", keepChoiceRefused(files, err), err)
	}
	send := func(ids string) error {
		var sent bool
		err := p.send(ctx, apiRequest{method: http.MethodPost, path: "/torrents/selectFiles/" + url.PathEscape(c.ItemID), form: url.Values{"files": {ids}}, dispatched: &sent}, nil)
		if sent && q.Sent != nil {
			*q.Sent = true
		}
		return err
	}
	// A recorded pack attempt leaves only the chosen file to try.
	if ids := rdSelection(files, chosen); q.SelectCount == 0 && ids != chosen.ID {
		if err := send(ids); !errors.Is(err, ErrBlockedFile) {
			return e.withCooldown(err)
		}
	}
	return e.withCooldown(send(chosen.ID))
}
