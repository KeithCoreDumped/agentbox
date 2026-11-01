package grants

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var shmSizePattern = regexp.MustCompile(`^[0-9]+[mg]$`)

var readMemInfo = func() ([]byte, error) { return os.ReadFile("/proc/meminfo") }

// GPUShmSize is the private shared memory limit for GPU workspaces, in bytes.
const GPUShmSize int64 = 2 << 30

// EffectiveShmSize returns zero when Docker should use its daemon default.
func (g Grant) EffectiveShmSize() int64 {
	if g.ShmSize != 0 {
		return g.ShmSize
	}
	if g.GPU {
		return GPUShmSize
	}
	return 0
}
func parseShmSize(value, platform string) (int64, error) {
	if !shmSizePattern.MatchString(value) {
		return 0, fmt.Errorf("shm_size must be a positive integer with m or g suffix")
	}
	n, err := strconv.ParseInt(value[:len(value)-1], 10, 64)
	unit := int64(1 << 20)
	if strings.HasSuffix(value, "g") {
		unit = 1 << 30
	}
	if err != nil || n <= 0 || n > (1<<63-1)/unit {
		return 0, fmt.Errorf("shm_size out of range")
	}
	n *= unit
	if n < 64<<20 {
		return 0, fmt.Errorf("shm_size must be at least 64m")
	}
	if platform == "linux" {
		data, err := readMemInfo()
		if err != nil {
			return 0, fmt.Errorf("shm_size: %w", err)
		}
		limit, err := memTotal(data)
		if err != nil {
			return 0, err
		}
		if n > limit {
			return 0, fmt.Errorf("shm_size exceeds MemTotal (%d bytes)", limit)
		}
	}
	return n, nil
}
func memTotal(data []byte) (int64, error) {
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "MemTotal:" && f[2] == "kB" {
			n, e := strconv.ParseInt(f[1], 10, 64)
			if e == nil && n > 0 && n <= (1<<63-1)/1024 {
				return n * 1024, nil
			}
		}
	}
	return 0, fmt.Errorf("shm_size: cannot read MemTotal")
}
