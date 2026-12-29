// Package posterink measures and orders the text on artwork overlays.
package posterink

import (
	"math"
	"strconv"
	"strings"
)

type SegmentKind uint8

const (
	Text SegmentKind = iota
	Dot
	Bullet
	Pip
	Star
)

type Segment struct {
	Kind  SegmentKind
	Text  string
	Field Field
}

type Field uint8

const (
	Genre Field = iota
	Year
	Score
)

type Fields struct {
	Genre string
	Year  int
	Score string
}

type FieldPart struct {
	Field  Field
	Before []SegmentKind
}

// InfoSegments assembles only the requested, populated fields. The caller
// supplies separator order for its composition. Marks attached to the score
// can remain when the score is the first visible field.
func InfoSegments(fields Fields, order []FieldPart, leadingScoreMark bool) []Segment {
	out := make([]Segment, 0, len(order)*2)
	for _, part := range order {
		var value string
		switch part.Field {
		case Genre:
			value = strings.TrimSpace(fields.Genre)
		case Year:
			if fields.Year > 0 {
				value = strconv.Itoa(fields.Year)
			}
		case Score:
			value = strings.TrimSpace(fields.Score)
		}
		if value == "" {
			continue
		}
		hasPrevious := len(out) > 0
		for _, mark := range part.Before {
			if hasPrevious || (part.Field == Score && leadingScoreMark && mark == Star) {
				out = append(out, Segment{Kind: mark})
			}
		}
		out = append(out, Segment{Kind: Text, Text: value, Field: part.Field})
	}
	return out
}

// PlaceMeasuredLine returns whole-pixel pen positions for text with
// separately measured spaces before it. The first space is normally zero.
func PlaceMeasuredLine(widths, spaces []int, right int, center float64, centered bool) []int {
	width := 0
	for i, advance := range widths {
		width += spaces[i] + advance
	}
	left := right - width
	if centered {
		left += nearestEven(center - (float64(left)+float64(right))/2)
	}
	positions := make([]int, len(widths))
	for i, advance := range widths {
		positions[i] = left + spaces[i]
		left = positions[i] + advance
	}
	return positions
}

func nearestEven(v float64) int { return int(math.RoundToEven(v)) }

// FitMeasuredLabel finds a font size that fits when text is drawn with
// inexact pixel advances. A bisection bounds both work and fitting error.
func FitMeasuredLabel(size, limit float64, measure func(float64) (float64, error)) (float64, error) {
	width, err := measure(size)
	if err != nil || width <= limit {
		return size, err
	}
	lo, hi := min(1, size), size
	for hi-lo > .125 {
		mid := (lo + hi) / 2
		width, err = measure(mid)
		if err != nil {
			return 0, err
		}
		if width <= limit {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo, nil
}

// CornerBandAnchor resolves a measured inset against the diagonal span
// of a band. The raster grid can be finer than the destination pixels.
func CornerBandAnchor(width, length, thickness, grid, insetX, insetY float64, right bool) (float64, float64) {
	span := math.Ceil(math.Hypot(length, length)/2*grid+math.Hypot(thickness, thickness)/2*grid) / grid
	pixels := math.Floor(span)
	x := math.Floor(pixels*insetX) - span/2
	if right {
		x = width - x
	}
	return x, span/2 - math.Floor(pixels*insetY)
}
