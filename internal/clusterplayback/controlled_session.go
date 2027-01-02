package clusterplayback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
)

// controlledSession keeps public retirement on the coordinator for every
// distributed representation, including sessions without a recovery buffer.
// Worker status and transport remain internal; Stop never proves retirement.
type controlledSession struct {
	*remotetranscode.Session
	r         *Runtime
	sessionID string
}

func (s *controlledSession) EncoderRetirement() core.EncoderRetirement {
	token, _ := s.r.EncoderRetirement(s.ID())
	if token == nil {
		if s.Session != nil {
			return s.Session
		}
		return retiredToken{}
	}
	return token
}
func (s *controlledSession) EncoderDone() <-chan struct{} { return s.EncoderRetirement().EncoderDone() }
func (s *controlledSession) EncoderErr() error            { return s.EncoderRetirement().EncoderErr() }
func (s *controlledSession) Close() error                 { return s.RetireEncoder() }
func (s *controlledSession) RetireEncoder() error {
	s.r.Stop(s.ID())
	return s.EncoderErr()
}
func (s *controlledSession) RetireEncoderContext(ctx context.Context) error {
	s.r.stop(ctx, s.ID())
	return s.EncoderErr()
}

// Observe samples the worker that encodes this session. After a recovery onto
// this node there is no worker: a session looked up since then has no remote
// one, and a session handed out before still holds the lost one.
func (s *controlledSession) Observe(ctx context.Context) (*remotetranscode.ObservedSession, error) {
	if s.Session == nil || s.localFallbackSession() != nil {
		return nil, ErrPending
	}
	return s.Session.Observe(ctx)
}
