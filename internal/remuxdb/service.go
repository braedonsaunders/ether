package remuxdb

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/google/uuid"
)

const (
	hitTTL       = 6 * time.Hour
	missTTL      = 30 * time.Minute
	errorTTL     = time.Minute
	fetchTimeout = 15 * time.Second
	maxTitles    = 256
	workers      = 2
	queueSize    = 32
)

// Options configures a Service.
type Options struct {
	// Config returns the current settings; lookups follow changes at once.
	Config func() config.RemuxDB
	// Client defaults to Ether's metadata egress client.
	Client *http.Client
	// OnUpdate runs after a lookup stored files for a title, so detail
	// pages can be rebuilt with them.
	OnUpdate func()
	Now      func() time.Time
}

type entry struct {
	versions []Version
	expires  time.Time
}

// Service answers lookups from memory and fetches cold titles in the
// background, so a caller never waits on RemuxDB.
type Service struct {
	opts     Options
	clientID string
	ctx      context.Context
	cancel   context.CancelFunc
	queue    chan string
	wg       sync.WaitGroup

	mu      sync.Mutex
	titles  *lru.Cache[string, entry]
	pending map[string]bool
}

// New starts the background workers. They stay idle until the owner turns
// RemuxDB on.
func New(opts Options) *Service {
	if opts.Client == nil {
		opts.Client = egress.Client(egress.CapMetadata, fetchTimeout)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts,
		// RemuxDB requires a client id. A new one per start keeps lookups
		// from being linked across restarts.
		clientID: uuid.NewString(),
		ctx:      ctx,
		cancel:   cancel,
		queue:    make(chan string, queueSize),
		titles:   lru.New(lru.Options[string, entry]{MaxEntries: maxTitles}),
		pending:  map[string]bool{},
	}
	for range workers {
		s.wg.Go(s.work)
	}
	return s
}

// Close stops the workers and abandons queued lookups.
func (s *Service) Close() {
	s.cancel()
	s.wg.Wait()
}

// Lookup returns the facts RemuxDB holds for the file rel stands for, from
// memory only. A cold or stale title is fetched in the background; filePath
// is the selected file when Ether already knows it.
func (s *Service) Lookup(title *core.Title, rel core.Release, filePath string) (core.MediaInfo, bool) {
	if s == nil || !s.opts.Config().Enabled || rel.InfoHash == "" {
		return core.MediaInfo{}, false
	}
	id := TitleID(title)
	if id == "" {
		return core.MediaInfo{}, false
	}
	s.mu.Lock()
	e, ok := s.titles.Get(id)
	s.mu.Unlock()
	if !ok || !s.opts.Now().Before(e.expires) {
		s.schedule(id)
	}
	if !ok {
		return core.MediaInfo{}, false
	}
	var fileIdx *int
	if rel.Target != nil {
		fileIdx = rel.Target.FileIndex
		if filePath == "" {
			filePath = rel.Target.ExactFile
		}
	}
	v, ok := Match(e.versions, rel.InfoHash, fileIdx, filePath)
	if !ok {
		return core.MediaInfo{}, false
	}
	return MediaInfo(v), true
}

func (s *Service) schedule(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending[id] {
		return
	}
	select {
	case s.queue <- id:
		s.pending[id] = true
	default:
		// Full: the title is asked again the next time it is shown.
	}
}

func (s *Service) work() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case id := <-s.queue:
			s.fetch(id)
		}
	}
}

func (s *Service) fetch(id string) {
	ctx, cancel := context.WithTimeout(s.ctx, fetchTimeout)
	defer cancel()
	versions, err := Fetch(ctx, s.opts.Client, s.opts.Config().BaseURL, s.clientID, id)
	now := s.opts.Now()
	s.mu.Lock()
	delete(s.pending, id)
	switch {
	case err != nil:
		// Keep what an earlier lookup found and try again soon.
		prev, _ := s.titles.Peek(id)
		s.titles.Add(id, entry{versions: prev.versions, expires: now.Add(errorTTL)})
	case len(versions) == 0:
		s.titles.Add(id, entry{expires: now.Add(missTTL)})
	default:
		s.titles.Add(id, entry{versions: versions, expires: now.Add(hitTTL)})
	}
	s.mu.Unlock()
	if err != nil {
		if s.ctx.Err() == nil {
			slog.Debug("remuxdb lookup failed", "component", "remuxdb", "id", id, "err", err)
		}
		return
	}
	if len(versions) > 0 && s.opts.OnUpdate != nil {
		s.opts.OnUpdate()
	}
}
