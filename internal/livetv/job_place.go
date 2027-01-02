package livetv

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

// The lease on a recording job is a place like those on the lines (line_lease.go): while
// another server can take both over, the same loop writes them for the same short time,
// the same questions and promises keep them, and its guard ends everything that the
// recording reads and writes. A server that dies loses a recording for seconds.

// jobPlaceMark starts the second part of the holder of a job's place: node.job.generation.
const jobPlaceMark = "job."

// unclaimedLapse is how long a running recording whose server is gone keeps its line
// when nobody claims it.
const unclaimedLapse = 2 * time.Minute

type jobHold struct {
	rec     *dvrRecorder
	channel string
	leaving atomic.Bool // being handed to another server
}

// jobGeneration is the attempt a holder names, empty for a place on a line.
func jobGeneration(holder string) string {
	_, rest, _ := strings.Cut(holder, ".")
	generation, ok := strings.CutPrefix(rest, jobPlaceMark)
	if !ok {
		return ""
	}
	return generation
}

// shortJobs reports that every server that may claim a recording keeps it by the short lease.
func (s *Service) shortJobs() bool {
	return s.o.Node != "" && s.o.ShortRecordings != nil && s.o.ShortRecordings()
}

// jobSpan is how long a job's lease is written for from now.
func (s *Service) jobSpan() time.Duration {
	if s.shortJobs() {
		return shortPlaceFor
	}
	return dvrLeaseFor
}

// holdJob takes up the place of a job that was just claimed for span from claimed on.
func (d *dvrRuntime) holdJob(rec *dvrRecorder, lease dvr.Lease, channel string, claimed time.Time, span time.Duration) {
	s := d.s
	if s.o.Node == "" || !s.clustered() || lease.Generation == "" {
		return
	}
	l := &loginLease{key: "job\x00" + lease.Generation, holder: s.o.Node + "." + jobPlaceMark + lease.Generation,
		job: &jobHold{rec: rec, channel: channel}}
	rec.hold = l
	s.holdPlace(l, claimed, span)
	if !s.stopWith(l, rec.jobLost) {
		rec.jobLost()
	}
}

// jobLost ends what a recording reads and writes: this server can no longer tell that
// the job is still its own. Viewers on its input go with it, as they do when a line's
// guard passes: whoever claims the job opens the only connection. It waits for nothing.
// A server that stops has lost nothing: its recorders end and give their jobs back.
func (r *dvrRecorder) jobLost() {
	if r.d.s.serviceContext().Err() != nil || r.lost.Swap(true) {
		return
	}
	channel, s := r.hold.job.channel, r.d.s
	go func() {
		r.mu.Lock()
		cancel := r.cancel
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		s.invalidate(channel, "")
	}()
}

// dropJob forgets the place of a job before its lease is released.
func (s *Service) dropJob(l *loginLease) {
	if l == nil {
		return
	}
	p := &s.loginPool
	p.mu.Lock()
	if p.live[l.key] == l {
		delete(p.live, l.key)
	}
	p.mu.Unlock()
	l.unhook()
	l.timer.Stop()
	l.cancel()
}

// leased runs fn under the recording's lease and renews it. A renewal that was saved
// counts for the job's guard as a round's does. While that guard holds, nobody else can
// have claimed the job, so a lease that ran out in the database meanwhile, as in an
// outage that the other servers promised through, is taken up again.
func (r *dvrRecorder) leased(ctx context.Context, with func(context.Context, dvr.Lease, time.Duration, func(dvr.LeaseTx) error) error, fn func(dvr.LeaseTx) error) error {
	s, l := r.d.s, r.hold
	if l != nil {
		if !l.mayRead() {
			return dvr.ErrLeaseLost
		}
		with = s.recorder.store.RenewOwnedLease
	}
	span, sent := s.jobSpan(), time.Now()
	err := with(ctx, r.lease, span, fn)
	if err == nil && l != nil {
		s.placesWritten([]*loginLease{l}, []string{l.holder}, sent, span)
	}
	return err
}

// extendJobs is extendPlaces for the places of jobs.
func (s *Service) extendJobs(ctx context.Context, holders []string, span time.Duration) ([]string, error) {
	byGeneration := make(map[string]string, len(holders))
	generations := make([]string, 0, len(holders))
	for _, holder := range holders {
		if generation := jobGeneration(holder); generation != "" {
			byGeneration[generation] = holder
			generations = append(generations, generation)
		}
	}
	held, err := dvr.ExtendLeases(ctx, s.o.DB, generations, span)
	for i, generation := range held {
		held[i] = byGeneration[generation]
	}
	return held, err
}

// keepPromisedJobs writes down the jobs promised to other servers before anybody looks
// for one to claim.
func (s *Service) keepPromisedJobs(ctx context.Context) error {
	p := &s.loginPool
	p.mu.Lock()
	promised := map[string]time.Time{}
	for holder, until := range p.promised {
		if jobGeneration(holder) != "" {
			promised[holder] = until
		}
	}
	p.mu.Unlock()
	for holder, until := range promised {
		if left := time.Until(until); left > 0 {
			if _, err := s.extendJobs(ctx, []string{holder}, left); err != nil {
				return err
			}
		}
	}
	return nil
}

// stillShown reports that the server whose lease on a job ran out still has it. It is
// renewed for it then, as its places on the lines are (askHolders).
func (d *dvrRuntime) stillShown(ctx context.Context, id string) bool {
	s := d.s
	if s.o.AskPlaces == nil || s.o.Node == "" {
		return false
	}
	lease, out, err := d.store.RunOut(ctx, id)
	if err != nil || !out {
		return false
	}
	node := holderNode(lease.Holder)
	if node == "" || node == s.o.Node {
		return false
	}
	name := node + "." + jobPlaceMark + lease.Generation
	if !slices.Contains(s.o.AskPlaces(ctx, node, []string{name}), name) {
		return false
	}
	if _, err := s.extendJobs(ctx, []string{name}, LoginPlaceFor); err != nil {
		s.logger().Warn("dvr job of another server could not be renewed", "dvrJob", id, "error", err)
	}
	return true
}

// keepsLogin reports a recording here that keeps its sign-in between two starts: the row
// of that line stands for it already.
func (d *dvrRuntime) keepsLogin(job string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := d.active[job]
	return r != nil && r.login.Load() != nil
}

// keptForRecording refuses a viewer a line that a running recording has lost with its
// server and not got back yet: the row that kept it has run out, or there never was one.
func (s *Service) keptForRecording(ctx context.Context, channel, account string) error {
	d := s.recorder
	if d == nil || account == "" || s.o.Node == "" || !s.clustered() || recorderOf(ctx) != nil {
		return nil
	}
	jobs, err := d.store.Unfed(ctx, s.o.Now(), unclaimedLapse)
	if err != nil {
		s.logger().Warn("dvr could not tell which recordings wait for a line", "error", err)
		return nil // without the database there is no line to take either
	}
	need := 0
	for _, job := range jobs {
		if d.keepsLogin(job.ID) {
			continue
		}
		if c, err := s.Channel(ctx, job.Programme.ChannelID); err == nil && lineAccount(c) == account {
			need++
		}
	}
	// A viewer who joins an input that runs takes no line.
	if need == 0 || s.KeepsLiveInput(ctx, channel) || s.placesFree(ctx, account) > need {
		return nil
	}
	return &core.RecordingHoldsError{Holds: core.RecordingLine, Cause: ErrProviderBusy}
}

// placesFree is how many more streams an account has room for, as far as is known here.
func (s *Service) placesFree(ctx context.Context, account string) int {
	e, err := s.sourceEntry(ctx, account)
	if err != nil {
		return 0
	}
	limit := max(e.limit, 1)
	if e.pool == nil {
		return limit - s.inputRelay.taps.inUse(account)
	}
	var taken int
	if err := s.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_login_slots WHERE source_id=? AND until_ms>`+store.ClockMillisSQL(store.DialectOf(s.o.DB)), account).Scan(&taken); err != nil {
		return 0
	}
	return limit - taken
}
