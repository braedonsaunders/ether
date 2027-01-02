package clusterplayback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// FilmOutput identifies the actual grid and URL namespace the worker
// published. The request before placement doesn't contain either.
func (r *Runtime) FilmOutput(ctx context.Context, id, playID string) (core.HLSRequest, int64, error) {
	rt, err := r.route(ctx, id)
	if err != nil {
		return core.HLSRequest{}, 0, err
	}
	if rt.PlayID != playID || rt.Source != r.o.Self {
		return core.HLSRequest{}, 0, ErrDenied
	}
	a, err := r.readExecutionAdmission(ctx, rt)
	if err != nil {
		return core.HLSRequest{}, 0, err
	}
	return a.Request, rt.Fence.Generation, nil
}

// SupersedeFilm fences the exact execution whose input was on the lost
// full server. Attaching a reader cannot replace that worker's source URL.
// Leave the original capacity reserved until the worker proves retirement.
func (r *Runtime) SupersedeFilm(ctx context.Context, id, playID string, generation int64) error {
	rt, err := r.route(ctx, id)
	if err != nil {
		return err
	}
	if rt.PlayID != playID || rt.Fence.Generation != generation {
		return ErrDenied
	}
	h, err := r.readOperationGate(ctx, operationKey{r.o.Self.Cluster, id, generation})
	if err != nil {
		return err
	}
	if h.Gate.Binding.Route.Fence != rt.Fence {
		return ErrDenied
	}
	if h.Gate.Seal == nil {
		if _, err = r.recordOperationSeal(ctx, h.Gate.Binding, operationSeal{Actor: r.o.Self, Reason: sealCancellation}); err != nil {
			return err
		}
	}
	r.AbandonForLocalFallback(id)
	return nil
}
