//go:build linux

package netadmin

import (
	"os"
	"strconv"
	"strings"
)

const (
	capSetgidBit   = 6
	capSetuidBit   = 7
	capNetAdminBit = 12
)

func HasCapNetAdmin() bool { return hasCaps(capNetAdminBit) }

// CanChangeUser reports whether a child process may give up root. The systemd unit does not allow it.
func CanChangeUser() bool { return hasCaps(capSetuidBit, capSetgidBit) }

func hasCaps(bits ...uint) bool {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "CapEff:") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
		caps, err := strconv.ParseUint(value, 16, 64)
		if err != nil {
			return false
		}
		for _, bit := range bits {
			if caps&(1<<bit) == 0 {
				return false
			}
		}
		return true
	}
	return false
}
