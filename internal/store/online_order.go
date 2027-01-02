package store

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// The order of an upgrade's long steps.
//
// All its steps get turns, one after the other, so what is short is done soon. But ten
// long ones in turn all end late: on a library of three million titles they had a tenth
// of the time each, nothing was finished for hours, and what waited for them neither. So
// a step that has had onlineShortTurns is long, and of the long ones only onlineLongTogether
// go on, first those with the lowest place. One that fails, or waits for another step,
// takes nobody's place.

const (
	onlineShortTurns   = 50
	onlineLongTogether = 2
)

// Places in the order. The lower the earlier.
const (
	OnlineSoon   = 10 // a page is worse until it is done
	OnlineNext   = 20
	onlineCommon = 30
	OnlineLate   = 40
	// OnlineLast is for what nobody misses until it is there: alone, when nothing else of
	// the upgrade is left.
	OnlineLast = 50
)

var onlinePlaces = map[string]int{} // by component

// RegisterOnlinePlace says when in an upgrade the steps of component are done, if they
// are long. Call it from init.
func RegisterOnlinePlace(component string, place int) {
	regMu.Lock()
	defer regMu.Unlock()
	onlinePlaces[component] = place
}

func onlinePlace(key string) int {
	component, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(key, onlineUpgradeWork), " "), "/")
	regMu.Lock()
	defer regMu.Unlock()
	if place, ok := onlinePlaces[component]; ok {
		return place
	}
	return onlineCommon
}

// parkedLocked is the units of an upgrade that have to wait for others.
func (w *onlineWork) parkedLocked(now time.Time, ignoreDelay bool) map[string]bool {
	var long, last []string
	others := 0
	for _, key := range w.order {
		if !strings.HasPrefix(key, onlineUpgradeWork) || w.restsLocked(key) {
			continue
		}
		if at, delayed := w.retryAt[key]; delayed && !ignoreDelay && at.After(now) {
			continue
		}
		switch {
		case onlinePlace(key) == OnlineLast:
			last = append(last, key)
			continue
		case w.turns[key] >= onlineShortTurns:
			long = append(long, key)
		}
		others++
	}
	slices.SortStableFunc(long, func(a, b string) int {
		return cmp.Or(cmp.Compare(onlinePlace(a), onlinePlace(b)), strings.Compare(a, b))
	})
	parked := map[string]bool{}
	for _, key := range long[min(len(long), onlineLongTogether):] {
		parked[key] = true
	}
	if others != 0 {
		for _, key := range last {
			parked[key] = true
		}
	} else if len(last) > 1 {
		slices.Sort(last)
		for _, key := range last[1:] {
			parked[key] = true
		}
	}
	return parked
}
