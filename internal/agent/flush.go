// SPDX-License-Identifier: GPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
)

// fiFreeze is FIFREEZE, _IOWR('X', 119, int): it writes a filesystem's
// dirty data and its journal out, marks it clean, and blocks every write to
// it until it is thawed.
const fiFreeze = 0xC0045877

// rwDisk is a read-write disk as the agent mounted it at boot, which Flush
// freezes.
type rwDisk struct {
	// target is the disk's target, as the boot config names it.
	target string
	// place is where the target landed in the job's root, the disk's mount
	// point there.
	place string
	// dev is the block device's number, which every file on the disk's
	// filesystem carries as its st_dev.
	dev uint64
}

// flusher is the kernel's side of Flush, so it is tested without
// privilege.
type flusher interface {
	// sync writes every dirty page in the guest to its device: virtio-blk
	// for the disks, virtiofs for the mounts.
	sync()
	// freeze freezes the filesystem mounted at place, in the job's root,
	// that is the block device dev's.
	freeze(place string, dev uint64) error
}

// Flush writes everything on the VM's read-write mounts and disks through
// to the host, and leaves each read-write disk's ext4 clean, so its next
// mount needs no journal recovery (STO-9), as flush does; a disk that fails
// fails the call with FailedPrecondition. Once the agent's own flush, as
// its command exited, has ended, Flush answers with that flush's result,
// which already covers it.
func (s *server) Flush(context.Context, *agentv1.FlushRequest) (*agentv1.FlushResponse, error) {
	stopping, err := s.flushes.begin()
	if !stopping {
		defer s.flushes.end()
		err = s.flush()
	}
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "flush: %v", err)
	}
	return &agentv1.FlushResponse{}, nil
}

// flushCalls counts the Flush calls in flight, so the agent, once its own
// flush as its command exited has ended, lets them finish before it stops
// serving, rather than cutting them.
type flushCalls struct {
	mu sync.Mutex
	// n is the number of Flush calls in flight.
	n int
	// stopping is set once the agent's exit flush has ended, with its
	// result: a Flush that comes later answers with it.
	stopping bool
	result   error
}

// begin counts a Flush in, unless the agent is stopping: it then returns
// true, with the agent's own flush's result.
func (c *flushCalls) begin() (stopping bool, result error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return true, c.result
	}
	c.n++
	return false, nil
}

// end counts a Flush out.
func (c *flushCalls) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n--
}

// stop marks the agent stopping, with its own flush's result, and reports
// whether a Flush is in flight.
func (c *flushCalls) stop(result error) (inFlight bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopping, c.result = true, result
	return c.n > 0
}

// flush is sync(), then FIFREEZE on each read-write disk's mount. libkrun
// answers the guest's flushes with fsync of the host's files. The disks are
// never thawed: the VM stops right after, killed by the plugin, or as the
// agent exits once its command has. A disk that fails is reported, and the
// others are still frozen.
func (s *server) flush() error {
	f := s.flusher
	if f == nil {
		f = kernelFlusher{}
	}
	f.sync()
	var errs []error
	for _, d := range s.rwDisks {
		if err := f.freeze(d.place, d.dev); err != nil {
			errs = append(errs, fmt.Errorf("disk %s: %w", d.target, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.log.Info("flushed", "disks", len(s.rwDisks))
	return nil
}

// flushOnExit flushes the VM's read-write storage, if cfg gives it any, as
// the agent exits because its command has: else the VM stops with the
// command's last writes, and the steps', still in the guest's page cache,
// since the plugin flushes only a VM still running at Remove. It waits at
// most grace, so a hung guest can't keep the VM up: the flush's goroutine
// then ends with the agent. A flush that fails or outlives grace is
// logged; a Flush that comes once it has ended answers with its result.
//
// It returns how long the agent may still let the Flush calls in flight, a
// Remove's that came meanwhile, finish before it stops, so its stop
// doesn't cut them and the plugin sees them succeed: what is left of
// grace, or 0 when none is in flight.
func (s *server) flushOnExit(cfg *agentv1.BootConfig, grace time.Duration) time.Duration {
	if !hasReadWriteStorage(cfg) {
		return 0
	}
	deadline := time.Now().Add(grace)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	done := make(chan error, 1)
	go func() { done <- s.flush() }()
	select {
	case err := <-done:
		if err != nil {
			s.log.Warn("flush", "err", err)
		}
		if !s.flushes.stop(err) {
			return 0
		}
		s.log.Info("waiting for the Flush calls in flight")
		return max(time.Until(deadline), 0)
	case <-timer.C:
		s.log.Warn("the flush did not finish; the agent exits without it", "grace", grace)
		s.flushes.stop(fmt.Errorf("the agent's flush, as its command exited, did not finish within %v", grace))
		return 0
	}
}

// hasReadWriteStorage reports whether cfg gives the VM a read-write mount
// or disk.
func hasReadWriteStorage(cfg *agentv1.BootConfig) bool {
	for _, m := range cfg.GetMounts() {
		if m.GetReadWrite() {
			return true
		}
	}
	for _, d := range cfg.GetDisks() {
		if d.GetReadWrite() {
			return true
		}
	}
	return false
}

// kernelFlusher is the real flusher.
type kernelFlusher struct{}

func (kernelFlusher) sync() { syscall.Sync() }

// freeze opens place and freezes its filesystem, if it still is the disk's:
// a step may have unmounted the disk, which leaves it clean already, or
// mounted something else over it, which must not be frozen in its stead. A
// filesystem already frozen, by an earlier Flush, is no error.
func (kernelFlusher) freeze(place string, dev uint64) error {
	fd, err := syscall.Open(place, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", place, err)
	}
	defer func() { _ = syscall.Close(fd) }()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", place, err)
	}
	if st.Dev != dev {
		return fmt.Errorf("%s is no longer the disk's mount", place)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), fiFreeze, 0); errno != 0 && errno != syscall.EBUSY {
		return fmt.Errorf("freeze %s: %w", place, errno)
	}
	return nil
}
