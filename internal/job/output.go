// SPDX-License-Identifier: GPL-3.0-or-later

package job

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	jobv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/job/v1"
)

// outputDrain is how long, after a VM child has exited, the job process
// waits for its pipes to end. The VM child was the only holder of their
// write ends, so they end as it exits and the copies with them; the bound
// is for a process that holds one all the same, which must never keep the
// job process from reporting the VM's exit. What a pipe holds when the
// bound passes is still copied.
const outputDrain = 2 * time.Second

// vmOutput is what one VM writes on the host, which the job process alone
// puts in its files: its console, which libkrun writes to a pipe, and its VM
// child's stdout and stderr, the VM log, on another. Each pipe is copied
// into a boundedLog by a goroutine of its own.
//
// open makes it; then either started, once the VM child runs, followed by
// finish, once it has exited, or abandon, when it never started. Each path
// closes every descriptor and ends every goroutine.
type vmOutput struct {
	console, vmLog *outputPipe
	// deadline is when the copies end at the latest, asked once the VM
	// child has exited: outputDrain later, but for a test's.
	deadline func() time.Time
	copies   sync.WaitGroup
}

// outputPipe is one pipe of a VM's and the file it is copied into.
type outputPipe struct {
	// r is the job process's end; w the VM child's, which the job process
	// holds only until the VM child has started.
	r, w *os.File
	// file is a boundedLog, but for a test's: its Write never fails.
	file io.WriteCloser
	log  *slog.Logger
}

// outputOpener is openVMOutput, or a test's own, which holds a VM's files
// back.
type outputOpener func(vm *jobv1.VM, bound int64, log *slog.Logger) (*vmOutput, error)

// openVMOutput opens vm's console and VM log files, each held to bound
// bytes, and a pipe for each. log is the job process log.
func openVMOutput(vm *jobv1.VM, bound int64, log *slog.Logger) (*vmOutput, error) {
	console, err := openOutputPipe("console", vm.GetConsole(), bound, log)
	if err != nil {
		return nil, fmt.Errorf("console: %w", err)
	}
	vmLog, err := openOutputPipe("VM log", vm.GetVmLog(), bound, log)
	if err != nil {
		console.close()
		return nil, fmt.Errorf("VM log: %w", err)
	}
	return &vmOutput{console: console, vmLog: vmLog, deadline: func() time.Time { return time.Now().Add(outputDrain) }}, nil
}

// openOutputPipe opens the log file at path and a pipe to copy into it.
//
// The pipe's ends are close-on-exec, so only the VM child handed the write
// end holds it. The write end is blocking, as a child's stdout must be, and
// the read end non-blocking, so the runtime polls it, a read deadline can
// end its copy, and a read of what it holds never waits.
func openOutputPipe(what, path string, bound int64, log *slog.Logger) (*outputPipe, error) {
	log = log.With("output", what)
	file, err := openBoundedLog(path, bound, log)
	if err != nil {
		return nil, err
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return nil, errors.Join(fmt.Errorf("pipe: %w", err), file.Close())
	}
	if err := unix.SetNonblock(p[0], true); err != nil {
		return nil, errors.Join(fmt.Errorf("pipe: %w", err), unix.Close(p[0]), unix.Close(p[1]), file.Close())
	}
	return &outputPipe{
		r:    os.NewFile(uintptr(p[0]), what+" pipe"),
		w:    os.NewFile(uintptr(p[1]), what+" pipe"),
		file: file,
		log:  log,
	}, nil
}

// close closes both of the pipe's ends and its file. Closing one again does
// nothing.
func (p *outputPipe) close() {
	_ = p.w.Close()
	_ = p.r.Close()
	_ = p.file.Close()
}

// copy copies the pipe into its file until the pipe ends, which it does
// once every holder of its write end has closed it, or its read deadline
// passes, and then closes the read end and the file. The file's Write
// never fails, so nothing but the pipe ends the copy.
//
// A deadline that passes doesn't cost what the pipe holds by then, the VM
// child's last output while the copy was in a slow write: the copy takes
// that too, without waiting for more.
func (p *outputPipe) copy() {
	defer func() {
		_ = p.r.Close()
		_ = p.file.Close()
	}()
	_, err := io.Copy(p.file, p.r)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = p.drain()
	}
	switch {
	case errors.Is(err, errHeld):
		p.log.Warn("a process other than the VM child still holds the VM's output open: what it writes from now on is lost")
	case err != nil:
		p.log.Warn("copying a VM's output", "err", err)
	}
}

// errHeld is drain's error for a pipe that hasn't ended: some process still
// holds its write end.
var errHeld = errors.New("the pipe is still held open")

// drain copies what the pipe holds into its file, and never waits for
// more: it returns nil when the pipe ended, and errHeld when it is empty,
// or has given more than a pipe holds, and so is still written to.
//
// Go fails every read past a file's deadline, whatever the pipe holds, so
// drain clears the deadline and reads the descriptor itself, which is
// non-blocking.
func (p *outputPipe) drain() error {
	if err := p.r.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	conn, err := p.r.SyscallConn()
	if err != nil {
		return err
	}
	var (
		n, holds int
		errno    error
	)
	if err := conn.Control(func(fd uintptr) { holds, errno = unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0) }); err != nil {
		return err
	}
	if errno != nil {
		return fmt.Errorf("the pipe's size: %w", errno)
	}
	buf := make([]byte, 32<<10)
	for took := 0; took <= holds; took += n {
		// One read, never waited for: the function is done whatever
		// the read returns.
		err := conn.Read(func(fd uintptr) bool {
			n, errno = unix.Read(int(fd), buf)
			return true
		})
		switch {
		case err != nil:
			return err
		case errors.Is(errno, unix.EINTR):
			n = 0
		case errors.Is(errno, unix.EAGAIN):
			return errHeld
		case errno != nil:
			return errno
		case n == 0:
			return nil
		default:
			_, _ = p.file.Write(buf[:n])
		}
	}
	return errHeld
}

// started is called once the VM child runs: it closes the job process's
// copies of the write ends, so each pipe ends when the VM child does, and
// starts the copies.
func (o *vmOutput) started() {
	for _, p := range []*outputPipe{o.console, o.vmLog} {
		_ = p.w.Close()
		o.copies.Go(p.copy)
	}
}

// abandon is called when the VM child never started: it closes everything.
func (o *vmOutput) abandon() {
	o.console.close()
	o.vmLog.close()
}

// finish is called once the VM child has exited: it returns when both
// copies have ended, so the files hold the VM's last output. A copy whose
// pipe another process holds open ends at the deadline.
func (o *vmOutput) finish() {
	o.endBy(o.deadline())
	o.copies.Wait()
}

// endBy makes each copy whose pipe hasn't ended by deadline end then.
func (o *vmOutput) endBy(deadline time.Time) {
	for _, p := range []*outputPipe{o.console, o.vmLog} {
		// A read end its copy has closed already takes no deadline.
		_ = p.r.SetReadDeadline(deadline)
	}
}
