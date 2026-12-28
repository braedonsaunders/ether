package core

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// ClipRequest binds a look moment to the channel and upcoming programme.
type ClipRequest struct {
	// Boundary is transient render scheduling metadata, excluded from clip hashes
	// and serialized requests so identical content keeps its cached master.
	Boundary time.Time `json:"-"`
	// AssetDigest overrides this channel's moment without changing its shared look.
	AssetDigest   string        `json:"assetDigest,omitempty"`
	AssetDuration time.Duration `json:"assetDuration,omitempty"`
	// ReelID and ReelClipID identify a break reel clip for playtime link resolution.
	ReelID     string `json:"reelId,omitempty"`
	ReelClipID string `json:"reelClipId,omitempty"`
	Bug        *BugSettings

	LookID    string
	Moment    string
	ChannelID string
	ViewerID  int64
	Bind      map[string]string
	Art       map[string]string
	Language  string
}
type ClipRef struct {
	Hash     string
	Duration time.Duration
	Path     string
}

// ChannelGraphics never renders synchronously. Clip only reads the local cache.
type ChannelGraphics interface {
	Duration(lookID, moment string) (time.Duration, bool)
	Clip(context.Context, ClipRequest) (ClipRef, bool)
	Ensure(context.Context, ClipRequest)
}

// PersonalPick is a viewer-safe programming candidate with its explanation.
type PersonalPick struct {
	Title  *Title
	Reason string
	Kind   string
	Score  float64
}

// PersonalPicker supplies background personal-channel rundown builders.
type PersonalPicker interface {
	Picks(context.Context, *User, map[string]float64, int) ([]PersonalPick, error)
}

type firstPicksKey struct{}

// WithFirstPicks asks a PersonalPicker for what it can choose at once, for a viewer whose
// recommendations are still being worked out. It gives them to first, and goes on to all
// of them.
func WithFirstPicks(ctx context.Context, first func([]PersonalPick)) context.Context {
	return context.WithValue(ctx, firstPicksKey{}, first)
}

// FirstPicks is what WithFirstPicks set on ctx, or nil.
func FirstPicks(ctx context.Context) func([]PersonalPick) {
	first, _ := ctx.Value(firstPicksKey{}).(func([]PersonalPick))
	return first
}

type partialPicksKey struct{}

// WithPartialPicks asks a PersonalPicker for what there is, however many series it can't
// read. Without it many of those are an error, for they mostly mean that a provider
// doesn't answer.
func WithPartialPicks(ctx context.Context) context.Context {
	return context.WithValue(ctx, partialPicksKey{}, true)
}

// PartialPicks reports whether WithPartialPicks was set on ctx.
func PartialPicks(ctx context.Context) bool { return ctx.Value(partialPicksKey{}) != nil }

// ChannelSegmentMetadata adds plugin policy metadata without expanding base fakes.
type ChannelSegmentMetadata interface {
	SegmentInfo(moment string) (name, rating string, ok bool)
}

// BugSettings is a sparse owner override; nil fields inherit the look defaults.
type BugSettings struct {
	Position    string   `json:"position,omitempty"`
	Opacity     *float64 `json:"opacity,omitempty"`
	Style       string   `json:"style,omitempty"`
	Size        string   `json:"size,omitempty"`
	Source      string   `json:"source,omitempty"`
	FadeBreaks  *bool    `json:"fadeBreaks,omitempty"`
	FadeCredits *bool    `json:"fadeCredits,omitempty"`
}

func ResolveBug(base, override *BugSettings) BugSettings {
	opacity, fades, credits := .30, true, false
	b := BugSettings{Position: "bottomRight", Opacity: &opacity, Style: "monochrome", Size: "medium", Source: "logo", FadeBreaks: &fades, FadeCredits: &credits}
	for _, v := range []*BugSettings{base, override} {
		if v == nil {
			continue
		}
		if v.Position != "" {
			b.Position = v.Position
		}
		if v.Opacity != nil {
			b.Opacity = v.Opacity
		}
		if v.Style != "" {
			b.Style = v.Style
		}
		if v.Size != "" {
			b.Size = v.Size
		}
		if v.Source != "" {
			b.Source = v.Source
		}
		if v.FadeBreaks != nil {
			b.FadeBreaks = v.FadeBreaks
		}
		if v.FadeCredits != nil {
			b.FadeCredits = v.FadeCredits
		}
	}
	return b
}

func (b *BugSettings) Validate() error {
	if b == nil {
		return nil
	}
	for _, pair := range [][2]string{{b.Position, "topLeft topRight bottomLeft bottomRight"}, {b.Style, "monochrome original"}, {b.Size, "small medium large"}, {b.Source, "logo wordmark"}} {
		if pair[0] != "" && !slices.Contains(strings.Fields(pair[1]), pair[0]) {
			return fmt.Errorf("invalid corner logo setting")
		}
	}
	if b.Opacity != nil && (math.IsNaN(*b.Opacity) || *b.Opacity < .15 || *b.Opacity > .6) {
		return fmt.Errorf("corner logo opacity must be 15–60%%")
	}
	return nil
}
