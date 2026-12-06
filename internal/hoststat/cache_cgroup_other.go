//go:build !linux

package hoststat

func cacheMemoryGroups() []cacheMemoryGroup { return nil }
