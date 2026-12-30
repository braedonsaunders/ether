package livetv

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	steadyProbeBudget       = 7 * time.Second
	steadyWaveProbeBudget   = 3500 * time.Millisecond
	steadyMinRemainingProbe = 2500 * time.Millisecond
)

// raceSteadyInputsSeed gives each input a useful probe window rather than dividing
// the deadline by the channel's input count. Only three probes can be alive.
// Capped accounts are deliberately serial here; reservation and login leasing
// remain the authority for capacity already held by other channels/nodes.
//
// Probing and post-probe first-picture startup use separate bounded budgets:
// a dead source still fails inside the probe window so backups can take over,
// while an input that answered the probe gets its own startup window scaled
// from the probe's measured latency. Provider tune-gap waits happen before a
// candidate's probe timer starts so provider pacing never eats startup time.
func (s *Service) raceSteadyInputsSeed(ctx context.Context, c Channel, candidates []StreamSource, direct *directStreamState, manifest *cachedManifest) (*steadyAdmission, []TuneInputFailure, bool, bool, error) {
	ctx = withStartRefusals(ctx)
	type result struct {
		src         StreamSource
		account     string
		link        *steadyLink
		info        *core.MediaInfo
		startBudget time.Duration
		err         error
		// It sent without a keyframe that Ether can see, and is counted in left
		// already. The last input is tried all the same.
		gaveWay, last bool

		sourceOpenElapsed, probeElapsed, pictureElapsed time.Duration
	}
	life, cancel := context.WithCancel(ctx)
	defer cancel()

	var deadlineMu sync.Mutex
	probeDeadline := time.Now().Add(steadyProbeBudget)
	if dl, ok := ctx.Deadline(); ok && dl.Before(probeDeadline) {
		probeDeadline = dl
	}
	remainingProbe := func() time.Duration {
		deadlineMu.Lock()
		defer deadlineMu.Unlock()
		return max(time.Until(probeDeadline), 0)
	}
	restoreProbe := func(floor time.Duration) {
		deadlineMu.Lock()
		if target := time.Now().Add(floor); target.After(probeDeadline) {
			probeDeadline = target
			if dl, ok := ctx.Deadline(); ok && dl.Before(probeDeadline) {
				probeDeadline = dl
			}
		}
		deadlineMu.Unlock()
	}

	// The inputs that have not failed. The last one is tried even without a
	// keyframe that Ether can see.
	var left atomic.Int32
	left.Store(int32(len(candidates)))
	results := make(chan result, 3)
	pending := append([]StreamSource(nil), candidates...)
	active := map[string]int{}
	running := 0
	var winner *steadyAdmission
	var failures []TuneInputFailure
	var last error = core.ErrNotAvailable
	silent, radio := false, false
	// Every input is asked for a place before the viewer waits for one, once for all.
	var full []StreamSource
	var waitUntil time.Time
	waited, faulty := false, false
	var unseen *StreamSource // the first that gave way
	lastTried := false
	asks := &lineAsks{}
	for len(pending) > 0 || running > 0 || (len(full) > 0 && !waited || unseen != nil && !lastTried) && winner == nil && ctx.Err() == nil {
		if len(pending) == 0 && running == 0 && (len(full) == 0 || waited) {
			// The others don't work, so it is the last one after all.
			pending = []StreamSource{*unseen}
			failures = slices.DeleteFunc(failures, func(f TuneInputFailure) bool { return f.Input == unseen.ID })
			unseen = nil
			left.Store(1)
			restoreProbe(steadyProbeBudget)
		} else if len(pending) == 0 && running == 0 {
			waited = true
			pending, full = full, nil
			waitUntil = time.Now().Add(s.longestSlotWait(ctx, c, pending))
			restoreProbe(steadyProbeBudget)
		}
		// An input that waits for a place opens nothing yet, so all of them may wait.
		for winner == nil && life.Err() == nil && (running < 3 || waited) {
			if remainingProbe() < steadyMinRemainingProbe {
				if len(candidates) > 0 && len(failures) == 0 && errors.Is(last, core.ErrNotAvailable) {
					last = context.DeadlineExceeded
				}
				pending = nil
				break
			}
			index := -1
			account := ""
			var accountLimit int
			for j, src := range pending {
				account = src.AuthSourceID
				if account == "" {
					account = c.SourceID
				}
				entry, err := s.sourceEntry(life, account)
				// Those of an account that was full wait for the same line, one after another.
				if _, waits := asks.turn(account, src.ID); (waits || err == nil && entry.limit > 0) && active[account] > 0 {
					continue
				}
				if err == nil {
					accountLimit = entry.limit
				}
				index = j
				break
			}
			if index < 0 {
				break
			}
			src := pending[index]
			pending = append(pending[:index], pending[index+1:]...)
			serial := len(candidates) > 3
			if !serial && account != "" && accountLimit > 0 {
				for _, next := range pending {
					nextAccount := next.AuthSourceID
					if nextAccount == "" {
						nextAccount = c.SourceID
					}
					if nextAccount == account {
						serial = true
						break
					}
				}
			}
			active[account]++
			running++
			admission := context.WithValue(life, providerWaitKey{}, waitUntil)
			turn, waits := asks.turn(account, src.ID)
			_, again := asks.next[account]
			go func(src StreamSource, account string, serial bool) {
				turnCtx := life
				if waits {
					var err error
					turnCtx, err = s.awaitTurn(life, c, src, turn)
					if err == nil {
						restoreProbe(steadyProbeBudget)
					} else if !errors.Is(err, ErrProviderBusy) {
						results <- result{src: src, account: account, err: err}
						return
					}
				}
				ask := turnOf(turnCtx)
				var err error
				defer func() { ask.end(fullFor(err)) }()
				started := time.Now()
				var link *steadyLink
				var sourceOpenElapsed, probeElapsed, pictureElapsed, startBudget time.Duration
				var info *core.MediaInfo
				gaveWay, last := false, false
				defer func() {
					if recover() != nil {
						link.close(s)
						results <- result{src: src, account: account, err: core.ErrNotAvailable}
					}
				}()
				err = func() error {
					beforeOpen := remainingProbe()
					openBudget := beforeOpen
					// Up to three inputs keep the full probe window. Larger
					// lists get two waves with 3.5 seconds per candidate.
					if len(candidates) > 3 {
						openBudget = min(openBudget, steadyWaveProbeBudget)
					}
					openCtx, stopOpen := context.WithTimeout(life, openBudget)
					opened := time.Now()
					if ask != nil {
						openCtx = context.WithValue(openCtx, lineTurnKey{}, ask)
					}
					var err error
					link, err = s.linkSteadySourceWithState(openCtx, c, src, "broadcast-"+c.ID+"-admit-"+randomID(), s.latencyPolicy().TargetLatency()+s.latencyPolicy().SegmentDuration(), direct, manifest, admission)
					sourceOpenElapsed += time.Since(opened)
					stopOpen()
					if err != nil {
						return err
					}
					restoreProbe(min(beforeOpen, remainingProbe()+link.admissionWait))
					s.setInputAdmission(link.ss, true)
					s.markStart(turnCtx, link.ss, again)
					rem := remainingProbe()
					paceStarted := time.Now()
					paceWait, err := s.paceSessionInput(life, link.ss)
					sourceOpenElapsed += time.Since(paceStarted)
					if err != nil {
						return err
					}
					if paceWait > 0 {
						restoreProbe(rem)
					}
					probeBudget := remainingProbe()
					if len(candidates) > 3 {
						probeBudget = min(probeBudget, steadyWaveProbeBudget)
					}
					sniffBudget := probeBudget
					if serial {
						// When another candidate on the same capped account is
						// waiting behind this one, bound initial connect/sniff
						// so a silent primary leaves probe window for backup.
						sniffBudget = min(sniffBudget, steadyWaveProbeBudget)
					}
					// Steady reads the prefix before starting the codec probe.
					// Keep the original deadline for a silent provider, but
					// leave one full live sample after a late first byte when
					// there is no backup waiting.
					if len(candidates) == 1 {
						probeBudget += liveSampleBudget
					}
					rem = remainingProbe()
					probeStarted := time.Now()
					var waited time.Duration
					info, waited, err = s.probeSteadyLink(life, sniffBudget, probeBudget, c, link, func() bool {
						gaveWay, last = true, left.Add(-1) == 0
						return last
					})
					probeElapsed += time.Since(probeStarted) - waited
					restoreProbe(rem - probeElapsed)
					if err != nil {
						return err
					}
					startBudget = iptvSourceStartBudget(probeElapsed)
					startCtx, stopStart := context.WithTimeout(life, startBudget)
					pictureStarted := time.Now()
					err = s.primeAdmissionPicture(startCtx, c, link, info)
					pictureElapsed += time.Since(pictureStarted)
					stopStart()
					return err
				}()
				ask.end(fullFor(err))
				s.logger().Debug("live admission input finished", "channel", c.ID, "input", src.ID, "elapsed", time.Since(started), "source_open_elapsed", sourceOpenElapsed, "probe_elapsed", probeElapsed, "first_picture_elapsed", pictureElapsed, "success", err == nil)
				results <- result{src: src, account: account, link: link, info: info, startBudget: startBudget, err: err, gaveWay: gaveWay, last: last,
					sourceOpenElapsed: sourceOpenElapsed, probeElapsed: probeElapsed, pictureElapsed: pictureElapsed}
			}(src, account, serial)
		}
		if running == 0 {
			break
		}
		// Always drain the bounded workers before returning: no orphaned probes,
		// grants, login leases or reservations survive a losing attempt.
		r := <-results
		running--
		active[r.account]--
		if winner != nil || ctx.Err() != nil {
			r.link.close(s)
			pending = nil
			continue
		}
		if r.err == nil && r.info != nil && r.info.Video() != nil && liveInputHasAudio(r.info) {
			s.setInputAdmission(r.link.ss, false)
			r.link.format = steadyInputFormat(r.info)
			winner = &steadyAdmission{shape: s.steadyShapeFor(r.info), link: r.link, info: r.info, startBudget: r.startBudget,
				sourceOpenElapsed: r.sourceOpenElapsed, probeElapsed: r.probeElapsed, pictureElapsed: r.pictureElapsed}
			s.recordSourceHealth(c.ID, r.src, nil, false)
			cancel()
			pending = nil
			continue
		}
		if len(candidates) == 1 && r.err == nil && r.info != nil && len(r.info.Streams) > 0 {
			// Without sound or without a picture it plays the direct way, and goes on
			// with this connection.
			s.setInputAdmission(r.link.ss, false)
			winner = &steadyAdmission{link: r.link, info: r.info}
			cancel()
			continue
		}
		ours := false
		var grant *inputGrant
		if r.link != nil && r.err != nil {
			grant = s.sessionGrant(r.link.ss)
			h, known := s.inputHealth(r.link.ss)
			ours = known && h.sending() && endedByOurLimit(Diagnose("source_start", r.err), len(candidates) == 1)
		}
		r.link.close(s)
		lastTried = lastTried || r.last
		if r.gaveWay && !r.last && unseen == nil {
			unseen = &r.src
		}
		if unseen == nil && !r.gaveWay && r.err != nil {
			if again, soon := s.askLineAgain(ctx, asks, c, r.src, r.err); again {
				s.logger().Info("live admission refused while a line is closing; asking again", append(Diagnose("source_start", r.err).LogAttrs(), "channel", c.ID, "input", r.src.ID, "in", time.Until(asks.next[r.account].at))...)
				restoreProbe(steadyProbeBudget)
				if soon {
					pending = append([]StreamSource{r.src}, pending...)
				} else {
					pending = append(pending, r.src)
				}
				continue
			}
			if _, over := asks.over[r.account]; over {
				// The others of this account that had an answer wait for the same line.
				pending = slices.DeleteFunc(pending, func(src StreamSource) bool {
					same := cmp.Or(src.AuthSourceID, c.SourceID) == r.account && asks.skips(r.account, src.ID)
					if same {
						left.Add(-1)
						failures = append(failures, inputFailure(src.ID, r.err))
					}
					return same
				})
			}
		}
		if !r.gaveWay && (r.err == nil || !errors.Is(r.err, ErrProviderBusy) || waited) {
			left.Add(-1)
		}
		if r.err == nil && r.info != nil && len(r.info.Streams) > 0 {
			if r.info.Video() == nil {
				radio = true
			} else {
				silent = true
			}
			continue
		}
		if r.err == nil {
			r.err = core.ErrNotAvailable
		}
		if errors.Is(r.err, ErrProviderBusy) {
			if !waited {
				full = append(full, r.src)
				if r.gaveWay {
					left.Add(1)
				}
				continue
			}
			// The others of this account wait for the same place.
			pending = slices.DeleteFunc(pending, func(src StreamSource) bool {
				same := r.account != "" && cmp.Or(src.AuthSourceID, c.SourceID) == r.account
				if same {
					left.Add(-1)
					failures = append(failures, inputFailure(src.ID, r.err))
				}
				return same
			})
		}
		r.err = s.lineInUse(ctx, c, r.src, r.err)
		// A fault says more of the channel than an input that is only full.
		if busy := errors.Is(r.err, ErrProviderBusy); !busy || !faulty {
			last, faulty = r.err, !busy
		}
		failure := inputFailure(r.src.ID, r.err)
		if grant != nil {
			grant.early.record(&failure, Diagnose("source_start", r.err))
		}
		failures = append(failures, failure)
		if !ours && !errors.Is(r.err, ErrProviderBusy) && !errors.Is(r.err, ErrProviderPaced) && !errors.Is(r.err, ErrProviderAccountInactive) && life.Err() == nil {
			s.recordSourceHealth(c.ID, r.src, r.err, false)
		}
	}
	if winner == nil && ctx.Err() != nil {
		last = ctx.Err()
	}
	return winner, failures, silent, radio, last
}

// admissionDecoder transfers exactly one already decoded frame, then resumes
// the same decoder without another upstream open or keyframe wait.
type admissionDecoder struct {
	transcode.Decoder
	first   *transcode.RawFrame
	firstMu sync.Mutex
}

func (d *admissionDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if err := ctx.Err(); err != nil {
		return transcode.RawFrame{}, err
	}
	d.firstMu.Lock()
	first := d.first
	d.first = nil
	d.firstMu.Unlock()
	if first != nil {
		return *first, nil
	}
	return d.Decoder.Next(ctx)
}

func (d *admissionDecoder) Close() error {
	d.firstMu.Lock()
	if d.first != nil {
		d.first.ReleaseVideo()
		d.first = nil
	}
	d.firstMu.Unlock()
	return d.Decoder.Close()
}

func (d *admissionDecoder) StarvingErrors() (time.Duration, bool) {
	if source, ok := d.Decoder.(starving); ok {
		return source.StarvingErrors()
	}
	return 0, false
}

func (d *admissionDecoder) PictureAway() time.Duration { return pictureAway(d.Decoder) }

func (d *admissionDecoder) RetrySlowLiveVideo() bool {
	source, ok := d.Decoder.(slowLiveVideoRetrier)
	return ok && source.RetrySlowLiveVideo()
}

func (d *admissionDecoder) Diagnostics() string {
	if source, ok := d.Decoder.(interface{ Diagnostics() string }); ok {
		return source.Diagnostics()
	}
	return ""
}

func (s *Service) setInputAdmission(ss *session, admitting bool) {
	s.inputRelay.mu.Lock()
	g := s.inputRelay.bySess[ss]
	s.inputRelay.mu.Unlock()
	if g != nil {
		if admitting {
			// Both the probe and the retained steady link can join a
			// stalled tap before the planner installs its decoder.
			ss.mu.Lock()
			g.backupWaiting.Store(hasAccountBackup(ss.info.Channel, g.histSrc))
			ss.mu.Unlock()
		}
		g.admitting.Store(admitting)
		if !admitting { // the start is over
			g.starting.Store(false)
			g.lineBusy.Store(false)
		}
	}
}

// primeAdmissionPicture runs only while a viewer is tuning. The winning
// decoder outlives the attempt context; losers are closed before admission
// returns. Its first frame is retained rather than opening the provider again.
func (s *Service) primeAdmissionPicture(ctx context.Context, c Channel, link *steadyLink, info *core.MediaInfo) error {
	if info == nil || info.Video() == nil || !liveInputHasAudio(info) {
		return nil
	}
	if code, _ := steadyRefusal(info); code != "" {
		return nil
	}
	runner, ok := s.transcoder().(transcode.ContinuousRunner)
	if !ok {
		return nil
	}
	input, err := s.relayInput(link.ss)
	if err != nil {
		return err
	}
	// Opening the decoder also counts against first-picture startup. Use the
	// link lifetime for the decoder so a successful one can keep playing, but
	// cancel it if the startup attempt expires before ownership transfers.
	stopStartup := context.AfterFunc(ctx, link.ss.cancel)
	defer stopStartup()
	reserve := s.stabilityReserve(c) > 0
	input, picturesIn := s.pairedInput(link.ss, input)
	d, err := runner.StartDecoder(link.ss.ctx, transcode.DecoderRequest{SessionID: link.ss.info.ID, Channel: link.ss.info.Channel.ID, InputURL: input, Format: s.steadyShapeFor(info).format, Live: true, PoolVideo: true, PrimeLive: !reserve, ReserveStart: reserve, InputFormat: steadyInputFormat(info), InputVideo: info.Video(), LiveDecode: &link.decode, LiveInputKey: link.decodeInputKey(), PicturesIn: picturesIn})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	first, err := d.Next(ctx)
	if err != nil {
		link.ss.cancel()
		_ = d.Close()
		return err
	}
	if !stopStartup() || ctx.Err() != nil {
		link.ss.cancel()
		first.ReleaseVideo()
		_ = d.Close()
		return ctx.Err()
	}
	link.primedDecoder = &admissionDecoder{Decoder: d, first: &first}
	return nil
}
