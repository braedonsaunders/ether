package lru

import "testing"

// A cache that is used without its owner's lock is found by any test in which two calls meet,
// not only when the map notices by chance: then the whole server ends.
func TestTwoAtOnceAreFound(t *testing.T) {
	if race {
		t.Skip("the race detector looks itself")
	}
	for name, use := range map[string]func(*Cache[int, int]){
		"Get": func(c *Cache[int, int]) { c.Get(1) }, "Peek": func(c *Cache[int, int]) { c.Peek(1) },
		"Add": func(c *Cache[int, int]) { c.Add(2, 2) }, "Remove": func(c *Cache[int, int]) { c.Remove(1) },
		"Len": func(c *Cache[int, int]) { c.Len() },
	} {
		c := New(Options[int, int]{})
		c.Add(1, 1)
		c.RemoveFunc(func(int, int) bool { // inside here somebody else comes
			beside := make(chan any)
			go func() {
				defer func() { beside <- recover() }()
				use(c)
			}()
			if <-beside == nil {
				t.Errorf("%s beside another call wasn't found", name)
			}
			return false
		})
	}
}

// Whoever is told of an evicted entry may ask the cache, under the same lock.
func TestEvictionMayAskTheCache(t *testing.T) {
	var c *Cache[int, int]
	left := 0
	c = New(Options[int, int]{MaxEntries: 1, OnEvict: func(int, int) { left = c.Len() }})
	c.Add(1, 1)
	c.Add(2, 2)
	if v, ok := c.Get(2); !ok || v != 2 || left != 1 {
		t.Fatalf("%d, %t, %d left", v, ok, left)
	}
}
