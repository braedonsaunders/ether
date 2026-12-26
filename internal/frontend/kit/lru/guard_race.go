//go:build race

package lru

// race: the detector finds unlocked use by itself, and the guard's counter would hide it from it.
const race = true
