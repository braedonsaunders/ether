package hoststat

import (
	"os"
	"runtime/debug"
	"sync"
)

const (
	smallHostMemoryBudget = 2 << 30
	softwareEncoderMemory = 450 << 20
)

type encoderMemoryBudget struct {
	capacity  uint64
	heapLimit int64
}

var effectiveEncoderMemory = sync.OnceValue(func() encoderMemoryBudget {
	groups := memoryGroups("")
	cgroup, source := cgroupLimit(groups)
	budget := (MemoryCapacity{Physical: PhysicalMemory(), Cgroup: cgroup}).Effective()
	if budget == 0 || budget > smallHostMemoryBudget {
		return encoderMemoryBudget{capacity: budget}
	}
	meminfo, _ := os.ReadFile("/proc/meminfo")
	swap := cgroupSwap(groups, source, parseHostSwap(string(meminfo)))
	return encoderMemoryBudget{capacity: budget, heapLimit: containerMemoryLimit(budget, swap)}
})

// SmallMemoryHost reports whether the effective RAM or cgroup budget is known
// and at most 2 GiB.
func SmallMemoryHost() bool {
	budget := effectiveEncoderMemory().capacity
	return budget > 0 && budget <= smallHostMemoryBudget
}

var encoderMemory struct {
	sync.Mutex
	active        bool
	previousLimit int64
	adjusted      bool
}

// ReserveSoftwareEncoderMemory reserves memory for one software encoder on a
// small host. Release only once the encoder has exited.
func ReserveSoftwareEncoderMemory() (release func(), admitted bool) {
	if !SmallMemoryHost() {
		return nil, true
	}
	encoderMemory.Lock()
	defer encoderMemory.Unlock()
	if encoderMemory.active {
		return nil, false
	}
	encoderMemory.active = true
	if os.Getenv("GOMEMLIMIT") != "" {
		return releaseSoftwareEncoderMemory, true
	}
	encoderMemory.adjusted = true
	encoderMemory.previousLimit = debug.SetMemoryLimit(-1)
	base := min(encoderMemory.previousLimit, effectiveEncoderMemory().heapLimit)
	// Keep a usable target on hosts or explicit limits smaller than two reserves.
	debug.SetMemoryLimit(base - min(base/2, softwareEncoderMemory))
	return releaseSoftwareEncoderMemory, true
}

func releaseSoftwareEncoderMemory() {
	encoderMemory.Lock()
	defer encoderMemory.Unlock()
	if encoderMemory.adjusted {
		debug.SetMemoryLimit(encoderMemory.previousLimit)
		encoderMemory.adjusted = false
	}
	encoderMemory.active = false
}
