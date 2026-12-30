package transcode

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPointedPreviewPreservesAnotherPlaysSheet(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	other := core.TrickplaySource{InputURL: "http://127.0.0.1/src/other/one",
		Request: &core.TrickplayRequest{Slots: 4, Pointed: true}}
	point := core.TrickplaySource{InputURL: "http://127.0.0.1/src/own/one",
		Request: &core.TrickplayRequest{Slots: 1, Pointed: true}}
	job := thumbJob{source: other, cancel: cancel, pending: []core.TrickplaySource{other}}
	job.pointAt(point)
	if ctx.Err() != nil || !slices.ContainsFunc(job.pending, func(src core.TrickplaySource) bool {
		return src.InputURL == other.InputURL && src.Request == other.Request
	}) {
		t.Errorf("another play's sheet was dropped or canceled: canceled=%v, pending=%d", ctx.Err(), len(job.pending))
	}
}

func TestPointedPreviewCancelsItsOwnWaitingPicture(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := core.TrickplaySource{InputURL: "http://127.0.0.1/src/own/one",
		Request: &core.TrickplayRequest{Slots: 1, Pointed: true}}
	next := first
	next.Request = &core.TrickplayRequest{Start: 30 * time.Second, Slots: 1, Pointed: true}
	job := thumbJob{source: first, cancel: cancel}
	job.pointAt(next)
	if ctx.Err() == nil || len(job.pending) != 1 || job.pending[0].Request != next.Request {
		t.Errorf("old wait or new request was kept incorrectly: canceled=%v, pending=%d", ctx.Err(), len(job.pending))
	}
}

func TestPointedPreviewLetsAnExtractionAlreadyUnderwayFinish(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := core.TrickplaySource{InputURL: "http://127.0.0.1/src/own/one",
		Request: &core.TrickplayRequest{Slots: 1, Pointed: true}}
	next := first
	next.Request = &core.TrickplayRequest{Start: 30 * time.Second, Slots: 1, Pointed: true}
	job := thumbJob{source: first, cancel: cancel, previewStarted: true}
	job.pointAt(next)
	if ctx.Err() != nil || len(job.pending) != 1 || job.pending[0].Request != next.Request {
		t.Errorf("started extraction or next request was lost: canceled=%v, pending=%d", ctx.Err(), len(job.pending))
	}
}
