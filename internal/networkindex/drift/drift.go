// Package drift says how far the networks' copies of a series' popularity may lie from the
// title's own.
package drift

import "math"

// A copy is written when it is off by Far of itself AND by Floor. From Shown on, where
// the best known series are, ShownFar and ShownFloor are enough: two of them can stand the
// wrong way round in a network without rules while they are that near. Whether a popularity is known at all is never left wrong. And once in
// Cycle days, each title on its own, a copy that differs is written.
const (
	Far        = 0.30
	Floor      = 2.0
	Shown      = 10.0
	ShownFar   = 0.20
	ShownFloor = 2.0
	Cycle      = 30
)

// CandidateFloor and CandidateCeiling are how far a copy can lie from a popularity that a
// rule asks for: a title of at least v has one of at least CandidateFloor(v), and a title
// of at most v has one of at most CandidateCeiling(v). They mirror copyMoved
// of package networkindex: a copy c that was left is nearer to the title's p than the
// larger of Far*c and Floor. For p>=v that is c+Far*c>v or c+Floor>v, and for p<=v
// c-Far*c<v or c-Floor<v.
func CandidateFloor(v float64) float64 { return math.Min(v/(1+Far), v-Floor) - rounding(v) }

func CandidateCeiling(v float64) float64 {
	return math.Max(v/(1-Far), v+Floor) + rounding(v)
}

// rounding is more than the comparisons above can lose in the last digits.
func rounding(v float64) float64 { return 1e-9 * (1 + math.Abs(v)) }
