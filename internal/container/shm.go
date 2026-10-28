package container

import (
	"errors"
	"fmt"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
)

type shmError struct{ message string }

func (e *shmError) Error() string { return e.message }
func isShmError(err error) bool   { var e *shmError; return errors.As(err, &e) }
func validateSharedMemory(c Info, g grants.Grant) error {
	size := g.EffectiveShmSize()
	if size == 0 {
		return nil
	}
	if c.ShmSize == nil || *c.ShmSize != size || (c.IpcMode != "private" && c.IpcMode != "shareable") {
		return &shmError{fmt.Sprintf("candidate %s shared memory mismatch: %s; expected %d bytes, private or shareable IPC", c.Name, c.SharedMemory(), size)}
	}
	return nil
}
func discardShmCandidate(c Info, err error) error {
	if !isShmError(err) {
		return err
	}
	if cleanup := Remove(c.ID); cleanup != nil {
		return fmt.Errorf("removing failed shared memory candidate: %v; %v", cleanup, err)
	}
	return err
}
func (c Info) SharedMemory() string {
	if c.ShmSize == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d bytes, IPC %s", *c.ShmSize, c.IpcMode)
}
func ExpectedSharedMemory(g grants.Grant) string {
	if n := g.EffectiveShmSize(); n != 0 {
		return fmt.Sprintf("%d bytes", n)
	}
	return "daemon default"
}
func (c Info) SharedMemoryWarnings(g grants.Grant) []string {
	var warnings []string
	if c.ShmSize == nil {
		warnings = append(warnings, "shared memory: unknown (HostConfig missing)")
	} else if validateSharedMemory(c, g) != nil {
		warnings = append(warnings, "shared memory configuration mismatch; explicitly set shm_size in the grant and run agentbox upgrade (snapshot rebuild, preserves writable layer), or agentbox reset (discards writable layer, retains old generation)")
	}
	return append(warnings, c.SharedMemoryMountWarnings(g)...)
}

func (c Info) SharedMemoryMountWarnings(g grants.Grant) []string {
	var warnings []string
	mounted := false
	for _, m := range c.HostMounts {
		if m.Target == "/dev/shm" {
			mounted = true
		}
	}
	for _, m := range c.LiveMounts() {
		if m.Destination == "/dev/shm" {
			mounted = true
		}
	}
	for _, m := range g.Mounts {
		if m.Path == "/dev/shm" {
			mounted = true
		}
	}
	if mounted {
		warnings = append(warnings, "/dev/shm mount uses host shared memory: shm_size does not take effect and memory is shared with host processes")
	}
	return warnings
}
