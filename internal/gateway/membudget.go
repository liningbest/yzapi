package gateway

import (
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	minAutoBodyBudget = 256 << 20 // 256 MiB floor
	maxAutoBodyBudget = 4 << 30   // 4 GiB ceiling
	defaultBodyBudget = 512 << 20 // fallback when no host/cgroup/GOMEMLIMIT is detectable
)

// effectiveBodyMemoryBytes returns the request-body memory budget in bytes.
// When configuredMB > 0, the administrator's explicit setting is honoured.
// When configuredMB <= 0 (auto mode), it computes 1/4 of the smallest detected
// memory bound across GOMEMLIMIT, Linux cgroup v2/v1, and physical memory.
func effectiveBodyMemoryBytes(configuredMB int) int64 {
	if configuredMB > 0 {
		return int64(configuredMB) << 20
	}
	return autoBodyMemoryBudget()
}

func autoBodyMemoryBudget() int64 {
	var ceiling int64 = math.MaxInt64
	consider := func(v int64) {
		if v > 0 && v < ceiling {
			ceiling = v
		}
	}
	if gl := debug.SetMemoryLimit(-1); gl > 0 && gl < math.MaxInt64 {
		consider(gl)
	}
	consider(readCgroupMemoryLimit())
	consider(readHostMemoryLimit())

	if ceiling == math.MaxInt64 {
		return defaultBodyBudget
	}
	budget := ceiling / 4
	if budget < minAutoBodyBudget {
		budget = minAutoBodyBudget
	}
	if budget > maxAutoBodyBudget {
		budget = maxAutoBodyBudget
	}
	return budget
}

func readCgroupMemoryLimit() int64 {
	// cgroup v2
	if b, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		s := strings.TrimSpace(string(b))
		if s != "" && s != "max" {
			if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 {
				return v
			}
		}
	}
	// cgroup v1
	if b, err := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes"); err == nil {
		s := strings.TrimSpace(string(b))
		if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 && v < (1<<60) {
			return v
		}
	}
	return 0
}

func readHostMemoryLimit() int64 {
	// Linux /proc/meminfo
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil && kb > 0 {
						return kb * 1024
					}
				}
			}
		}
	}
	return 0
}
