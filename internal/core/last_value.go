package core

import "sync/atomic"

// LastValue keeps what Make returned for the last argument. A function that
// SQL calls for every row gets the same query each time. The value is shared,
// so nobody may change it.
type LastValue[T any] struct {
	Make func(string) T
	last atomic.Pointer[struct {
		key   string
		value T
	}]
}

func (v *LastValue[T]) Get(key string) T {
	if last := v.last.Load(); last != nil && last.key == key {
		return last.value
	}
	value := v.Make(key)
	v.last.Store(&struct {
		key   string
		value T
	}{key, value})
	return value
}
