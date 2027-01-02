package segcache

import "sync"

// keyLocks is one lock for each key in use, and none for the others: whoever waits
// for one key never waits for the disk work on another.
type keyLocks[K comparable] struct {
	mu   sync.Mutex
	held map[K]*countedLock
}

type countedLock struct {
	sync.RWMutex
	users      int32
	discarding bool // a rejected picture is being unlinked, guarded by RWMutex
}

// keyLock is the lock of one key, for one Lock or RLock and its unlock.
type keyLock[K comparable] struct {
	of   *keyLocks[K]
	key  K
	lock *countedLock
}

func (l *keyLocks[K]) key(k K) keyLock[K] {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.held[k]
	if c == nil {
		if l.held == nil {
			l.held = make(map[K]*countedLock)
		}
		c = &countedLock{}
		l.held[k] = c
	}
	c.users++
	return keyLock[K]{l, k, c}
}

func (k keyLock[K]) done() {
	k.of.mu.Lock()
	defer k.of.mu.Unlock()
	if k.lock.users--; k.lock.users == 0 {
		delete(k.of.held, k.key)
	}
}

func (k keyLock[K]) Lock()    { k.lock.Lock() }
func (k keyLock[K]) Unlock()  { k.lock.Unlock(); k.done() }
func (k keyLock[K]) RLock()   { k.lock.RLock() }
func (k keyLock[K]) RUnlock() { k.lock.RUnlock(); k.done() }

func (k keyLock[K]) TryLock() bool {
	locked := k.lock.TryLock()
	if !locked {
		k.done()
	}
	return locked
}

type segmentKey struct {
	release string
	segment int
}
