package core

import "time"

// SashSeason holds the mirrored release schedule for one regular season.
type SashSeason struct {
	Number, Expected, Episodes, FirstNumber, LastNumber, Aired  int
	Premiere, LastAired, Next, LastNonPremiere, NextNonPremiere time.Time
}

// SashHomeDates keeps the type of a film's first release in each home format.
type SashHomeDates struct {
	Digital, Physical, TV time.Time
}
