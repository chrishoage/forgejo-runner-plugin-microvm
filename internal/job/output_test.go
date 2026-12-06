// SPDX-License-Identifier: GPL-3.0-or-later

package job

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/encoding/protodelim"

	jobv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/job/v1"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/testbin"
)

// fakeConsoleVM writes a shell script standing in for the job binary whose
// VM child opens its spec's console as libkrun does, by its path, creating
// and truncating it, as fd 9, and then does script, with the path in
// $console. No test runs its own binary.
func fakeConsoleVM(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runner-microvm-job")
	testbin.Write(t, path, "#!/bin/sh\n[ \"$1\" = vm ] || exit 99\n"+
		"console=$(tr -d '\\000' | grep -ao '/proc/self/fd/[0-9]*' | head -n 1)\n"+
		"exec 9>\"$console\" || exit 96\n"+script+"\n")
	return path
}

// runLogged runs the job process on spec, bounded by vmsBound, and returns
// its events, its job process log and its error.
func runLogged(ctx context.Context, t *testing.T, spec *jobv1.Spec) ([]*jobv1.Event, string, error) {
	t.Helper()
	var in, out bytes.Buffer
	if _, err := protodelim.MarshalTo(&in, spec); err != nil {
		t.Fatal(err)
	}
	// Closed before it returns, so a test can count what a job leaves open.
	live, liveW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = live.Close()
		_ = liveW.Close()
	}()
	log, logged := testLog()
	ctx, cancel := context.WithTimeout(ctx, vmsBound)
	defer cancel()
	th := startThread()
	err = run(ctx, &in, &out, live, th, log, new(slog.LevelVar))
	th.stop()
	if ctx.Err() != nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("the job process still ran %v later:\n%s", vmsBound, logged)
	}
	var events []*jobv1.Event
	r := bufio.NewReader(&out)
	for {
		ev := &jobv1.Event{}
		if e := protodelim.UnmarshalFrom(r, ev); errors.Is(e, io.EOF) {
			break
		} else if e != nil {
			t.Fatalf("reading events: %v", e)
		}
		events = append(events, ev)
	}
	return events, logged.String(), err
}

// vmExited returns the VMExited among events, which must hold just one.
func vmExited(t *testing.T, events []*jobv1.Event) *jobv1.VMExited {
	t.Helper()
	var exited []*jobv1.VMExited
	for _, ev := range events {
		if x := ev.GetVmExited(); x != nil {
			exited = append(exited, x)
		}
	}
	if len(exited) != 1 {
		t.Fatalf("events = %v, want one VMExited", events)
	}
	return exited[0]
}

// The job process alone writes a VM's files: the VM child's spec names its
// console by the descriptor after its disks', a pipe's, and what the VM
// child writes there is in the console file, and its stdout and stderr in
// the VM log, by the time its VMExited is sent, whose tails hold them.
func TestRunCopiesAVMsOutput(t *testing.T) {
	t.Parallel()
	disk := filepath.Join(t.TempDir(), "store.ext4")
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// fd 5 is the disk, so fd 6 is the console.
	spec := testJobSpec(t, fakeConsoleVM(t, `[ "$console" = /proc/self/fd/6 ] || exit 95
[ -p /proc/self/fd/6 ] && [ -p /proc/self/fd/1 ] && [ -p /proc/self/fd/2 ] || exit 94
echo booting; echo 'libkrun warns' >&2; echo 'the guest panics' >&9; exit 3`))
	vm := spec.GetVms()[0]
	vm.Disks = []*jobv1.Disk{{Source: disk, BlockId: "disk0"}}
	events, logged, err := runLogged(t.Context(), t, spec)
	if err != nil {
		t.Fatal(err)
	}
	x := vmExited(t, events)
	if x.GetExitCode() != 3 {
		t.Errorf("exit code = %d, want 3:\n%s", x.GetExitCode(), logged)
	}
	if want := "the guest panics\n"; x.GetConsoleTail() != want {
		t.Errorf("console tail = %q, want %q", x.GetConsoleTail(), want)
	}
	if want := "booting\nlibkrun warns\n"; x.GetLogTail() != want {
		t.Errorf("log tail = %q, want %q", x.GetLogTail(), want)
	}
	for path, want := range map[string]string{vm.GetConsole(): "the guest panics\n", vm.GetVmLog(): "booting\nlibkrun warns\n"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Errorf("%s holds %q, %v; want %q", path, b, err, want)
		}
	}
	if strings.Contains(logged, "level=WARN") {
		t.Errorf("the job process log warns:\n%s", logged)
	}
}

// A VM that writes its console and its VM log past the bound and then exits
// leaves each file within it, starting with the marker line, and its
// VMExited's tails are the end of what it wrote: the copies end before the
// tails are read.
func TestRunBoundsAVMsOutput(t *testing.T) {
	t.Parallel()
	const consoleLine, logLine = "the guest says the same thing again\n", "libkrun warns again\n"
	const past = logBound + logBound/4
	spec := testJobSpec(t, fakeConsoleVM(t, `yes '`+strings.TrimSpace(consoleLine)+`' | head -n `+itoa(past/len(consoleLine))+` >&9
echo 'the console ends here' >&9
yes '`+strings.TrimSpace(logLine)+`' | head -n `+itoa(past/len(logLine))+`
echo 'the VM log ends here' >&2
exit 0`))
	vm := spec.GetVms()[0]
	events, logged, err := runLogged(t.Context(), t, spec)
	if err != nil {
		t.Fatal(err)
	}
	x := vmExited(t, events)
	if x.GetExitCode() != 0 {
		t.Fatalf("exit code = %d, want 0:\n%s", x.GetExitCode(), logged)
	}
	marker := dropMarker(logBound)
	for _, f := range []struct{ path, tail, line, last string }{
		{vm.GetConsole(), x.GetConsoleTail(), consoleLine, "the console ends here\n"},
		{vm.GetVmLog(), x.GetLogTail(), logLine, "the VM log ends here\n"},
	} {
		if len(f.tail) != tailBytes || !strings.HasSuffix(f.tail, f.line+f.last) {
			t.Errorf("%s: the tail is %d bytes ending %q, want %d ending with the last line written, %q",
				f.path, len(f.tail), f.tail[max(len(f.tail)-60, 0):], tailBytes, f.last)
		}
		b, err := os.ReadFile(f.path)
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		if len(got) > logBound || len(got) < logBound/2 {
			t.Errorf("%s holds %d bytes, want its newest half or more, within %d", f.path, len(got), logBound)
		}
		body, ok := strings.CutPrefix(got, marker)
		if !ok {
			t.Errorf("%s starts %q, want the marker line %q", f.path, got[:min(len(got), 120)], marker)
		}
		// From a line's start, then whole lines to the last one.
		if rest := strings.TrimSuffix(body, f.last); strings.ReplaceAll(rest, f.line, "") != "" {
			t.Errorf("%s holds something other than whole lines %q after the marker, then %q", f.path, f.line, f.last)
		}
		if _, err := os.Lstat(f.path + rewriteSuffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a temporary file is left beside %s: %v", f.path, err)
		}
	}
	if strings.Contains(logged, "level=WARN") {
		t.Errorf("the job process log warns:\n%s", logged)
	}
}

// A VM whose files can't be written, as on a full state filesystem, keeps
// running: the job process drains both pipes, far more than a pipe holds,
// and drops the output, with one line for each file in the job process log.
func TestRunDrainsAVMWhoseFilesCantBeWritten(t *testing.T) {
	t.Parallel()
	spec := testJobSpec(t, fakeConsoleVM(t, `head -c 1048576 /dev/zero >&9
head -c 1048576 /dev/zero
head -c 1048576 /dev/zero >&9
exit 4`))
	vm := spec.GetVms()[0]
	// Every write to /dev/full fails with ENOSPC.
	for _, path := range []string{vm.GetConsole(), vm.GetVmLog()} {
		if err := os.Symlink("/dev/full", path); err != nil {
			t.Fatal(err)
		}
	}
	events, logged, err := runLogged(t.Context(), t, spec)
	if err != nil {
		t.Fatal(err)
	}
	if x := vmExited(t, events); x.GetExitCode() != 4 {
		t.Errorf("exit code = %d, want the VM child's own, 4: it wrote everything it had to\n%s", x.GetExitCode(), logged)
	}
	for _, f := range []struct{ output, path string }{{"console", vm.GetConsole()}, {`"VM log"`, vm.GetVmLog()}} {
		n := 0
		for line := range strings.Lines(logged) {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, "output="+f.output) && strings.Contains(line, "file="+f.path) &&
				strings.Contains(line, "vm=echo") && strings.Contains(line, "no space left on device") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("the job process log has %d warnings for the %s, want one naming the VM, the file and the error:\n%s", n, f.output, logged)
		}
	}
	if n := strings.Count(logged, "level=WARN"); n != 2 {
		t.Errorf("the job process log has %d warnings, want one for each file:\n%s", n, logged)
	}
}

// A process that holds a VM's pipes open after its VM child has exited
// can't keep the job process from reporting the exit: the copies take what
// the pipes hold, end at the deadline, and close their read ends, so the
// holder's next write fails.
func TestVMOutputEndsThoughAnotherProcessHoldsItOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vm := &jobv1.VM{Name: "held", Console: filepath.Join(dir, "console"), VmLog: filepath.Join(dir, "vm.log")}
	log, logged := testLog()
	o, err := openVMOutput(vm, testBound, log)
	if err != nil {
		t.Fatal(err)
	}
	// Passed already, so finish waits for nothing but the copies.
	o.deadline = time.Now
	// The other holder's copies of the write ends.
	var held []*os.File
	for _, p := range []*outputPipe{o.console, o.vmLog} {
		fd, err := unix.FcntlInt(p.w.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			o.abandon()
			t.Fatal(err)
		}
		f := os.NewFile(uintptr(fd), "held")
		defer func() { _ = f.Close() }()
		held = append(held, f)
		if _, err := f.WriteString("last words\n"); err != nil {
			o.abandon()
			t.Fatal(err)
		}
	}
	o.started()
	finished := make(chan struct{})
	go func() {
		o.finish()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(vmsBound):
		t.Fatalf("finish still waits %v later, its deadline passed", vmsBound)
	}
	for _, path := range []string{vm.GetConsole(), vm.GetVmLog()} {
		if b, err := os.ReadFile(path); err != nil || string(b) != "last words\n" {
			t.Errorf("%s holds %q, %v; want what the pipe held", path, b, err)
		}
	}
	// Another test's child, between its fork and its exec, may hold a
	// read end for a moment more.
	for _, f := range held {
		for deadline := time.Now().Add(vmsBound); ; time.Sleep(time.Millisecond) {
			_, err := f.WriteString("x")
			if errors.Is(err, syscall.EPIPE) {
				break
			}
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("a write to a pipe whose copy has ended: %v, want EPIPE: its read end is closed", err)
			}
		}
	}
	if got := logged.String(); strings.Count(got, "level=WARN") != 2 || strings.Count(got, "still holds") != 2 {
		t.Errorf("the job process log holds, want one warning for each pipe:\n%s", got)
	}
}

// heldWriter is a log file whose writes wait until its test releases them,
// as a write to a saturated state disk waits: a rewrite copies up to half
// the bound.
type heldWriter struct {
	io.WriteCloser
	// entered is closed once a first Write waits.
	entered chan struct{}
	// release is closed by the test, once.
	release chan struct{}
	once    sync.Once
}

// holdFile puts a heldWriter in front of p's file, before its copy starts.
func holdFile(p *outputPipe) *heldWriter {
	h := &heldWriter{WriteCloser: p.file, entered: make(chan struct{}), release: make(chan struct{})}
	p.file = h
	return h
}

func (h *heldWriter) Write(p []byte) (int, error) {
	h.once.Do(func() { close(h.entered) })
	<-h.release
	return h.WriteCloser.Write(p)
}

// within fails t unless c is closed, or has a value, within vmsBound.
func within[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(vmsBound):
		t.Fatalf("%s: not %v later", what, vmsBound)
		panic("unreachable")
	}
}

// A copy that is in a slow write when the deadline passes still takes what
// its pipe holds by then, the VM's last output: a read past its deadline
// fails whatever the pipe holds, so the copy reads on without waiting. It
// warns of another holder only when there is one.
func TestVMOutputTakesWhatAPipeHoldsPastTheDeadline(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]bool{"a pipe its VM child's exit ended": false, "a pipe another process holds open": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			vm := &jobv1.VM{Name: "slow", Console: filepath.Join(dir, "console"), VmLog: filepath.Join(dir, "vm.log")}
			log, logged := testLog()
			o, err := openVMOutput(vm, testBound, log)
			if err != nil {
				t.Fatal(err)
			}
			file := holdFile(o.console)
			// The VM child's write end, and what it wrote first.
			fd, err := unix.FcntlInt(o.console.w.Fd(), unix.F_DUPFD_CLOEXEC, 0)
			if err != nil {
				o.abandon()
				t.Fatal(err)
			}
			w := os.NewFile(uintptr(fd), "the VM child's end")
			defer func() { _ = w.Close() }()
			if _, err := w.WriteString("booting\n"); err != nil {
				o.abandon()
				t.Fatal(err)
			}
			o.started()
			copied := make(chan struct{})
			go func() {
				o.copies.Wait()
				close(copied)
			}()
			var release sync.Once
			defer release.Do(func() { close(file.release) })
			// The copy is in its write: the VM child writes its last
			// words and exits, and the deadline passes.
			within(t, file.entered, "the console's copy writing what it read")
			if _, err := w.WriteString("last words\n"); err != nil {
				t.Fatal(err)
			}
			if !held {
				_ = w.Close()
			}
			o.endBy(time.Now())
			release.Do(func() { close(file.release) })
			within(t, copied, "the copies ending, their deadline passed")
			if b, err := os.ReadFile(vm.GetConsole()); err != nil || string(b) != "booting\nlast words\n" {
				t.Errorf("the console file holds %q, %v; want what the pipe held when the deadline passed too", b, err)
			}
			want := 0
			if held {
				want = 1
			}
			if got := logged.String(); strings.Count(got, "level=WARN") != want || strings.Count(got, "still holds") != want {
				t.Errorf("the job process log holds, want %d warnings of another holder:\n%s", want, got)
			}
		})
	}
}

// The job process finishes copying a VM's pipes before it reads the tails
// and sends that VM's VMExited: with a console file whose write waits, a
// VM child that writes a last line and exits is not reported until the
// write is let through, and the event's console tail is that line.
func TestRunVMsSendsVMExitedOnceItsOutputIsCopied(t *testing.T) {
	t.Parallel()
	const last = "the guest panics\n"
	spec := testJobSpec(t, fakeConsoleVM(t, "echo '"+strings.TrimSpace(last)+"' >&9; exit 3"))
	// finishing is closed once the job process, its VM child reaped, asks
	// by when the copies must end, which it then waits for.
	file, finishing := make(chan *heldWriter, 1), make(chan struct{})
	open := func(vm *jobv1.VM, bound int64, log *slog.Logger) (*vmOutput, error) {
		o, err := openVMOutput(vm, bound, log)
		if err != nil {
			return nil, err
		}
		file <- holdFile(o.console)
		deadline := o.deadline
		o.deadline = func() time.Time {
			close(finishing)
			return deadline()
		}
		return o, nil
	}
	// The VM's link, which a fake VM child never uses.
	link, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	live, _ := livenessPipe(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Should t end first, the job process's next send fails, which ends it.
	t.Cleanup(func() { _ = r.Close() })
	log, logged := testLog()
	ctx, cancel := context.WithTimeout(t.Context(), vmsBound)
	defer cancel()
	th := startThread()
	done := make(chan error, 1)
	go func() {
		err := runVMs(ctx, spec, []*os.File{link}, live, th, w, log, open)
		th.stop()
		_ = link.Close()
		_ = w.Close()
		done <- err
	}()
	events := make(chan *jobv1.Event, 8)
	go func() {
		defer close(events)
		for br := bufio.NewReader(r); ; {
			ev := &jobv1.Event{}
			if err := protodelim.UnmarshalFrom(br, ev); err != nil {
				return
			}
			events <- ev
		}
	}()
	held := within(t, file, "the VM's output being opened")
	var release sync.Once
	defer release.Do(func() { close(held.release) })
	if ev := within(t, events, "VMStarted"); ev.GetVmStarted() == nil {
		t.Fatalf("event = %v, want VMStarted:\n%s", ev, logged)
	}
	// The VM child has exited and been reaped, and its last line is in a
	// write that waits: the job process waits for it too, sending nothing.
	select {
	case ev := <-events:
		t.Fatalf("event = %v, sent while the copy of the VM's console was still in its write:\n%s", ev, logged)
	case <-finishing:
	case <-time.After(vmsBound):
		t.Fatalf("the job process still hasn't reaped its VM child %v later:\n%s", vmsBound, logged)
	}
	within(t, held.entered, "the console's copy writing the VM's last line")
	release.Do(func() { close(held.release) })
	x := within(t, events, "VMExited").GetVmExited()
	if x == nil || x.GetExitCode() != 3 || x.GetConsoleTail() != last {
		t.Errorf("event = %v, want VMExited with exit code 3 and the console tail %q:\n%s", x, last, logged)
	}
	if ev, more := <-events; more {
		t.Errorf("event = %v after VMExited, want none", ev)
	}
	if err := within(t, done, "the job process returning"); err != nil {
		t.Errorf("runVMs: %v\n%s", err, logged)
	}
}

// itoa is n in decimal, for a shell script.
func itoa(n int) string { return strconv.Itoa(n) }

// openFDs is how many descriptors the test process has open.
func openFDs(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

// outputGoroutines is the stacks of the goroutines that copy a VM's output
// or wait for its VM child, empty when there are none. The job network's
// own goroutines, which outlive it, are not counted.
func outputGoroutines() string {
	buf := make([]byte, 4<<20)
	var found []string
	for stack := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(stack, "job.(*outputPipe).copy") || strings.Contains(stack, "job.waitVM") || strings.Contains(stack, "job.(*vmOutput)") {
			found = append(found, stack)
		}
	}
	return strings.Join(found, "\n\n")
}

// The job process leaves no descriptor, goroutine or temporary file behind
// for a VM, however the VM ended: on its own, killed with its job, never
// started, with files that can't be opened or written, or with the job's
// context cancelled.
//
// Not parallel: it counts the test process's descriptors and goroutines,
// and Go runs the parallel tests only once this one has returned.
func TestRunLeavesNothingOfAVMsOutputBehind(t *testing.T) {
	paths := map[string]func(t *testing.T) (context.Context, *jobv1.Spec){
		"a VM that exits": func(t *testing.T) (context.Context, *jobv1.Spec) {
			return t.Context(), testJobSpec(t, fakeConsoleVM(t, "echo log; echo console >&9; exit 0"))
		},
		"a VM past its bound": func(t *testing.T) (context.Context, *jobv1.Spec) {
			return t.Context(), testJobSpec(t, fakeConsoleVM(t, "yes | head -c "+itoa(logBound+1)+" >&9; exit 0"))
		},
		"a service killed with its job": func(t *testing.T) (context.Context, *jobv1.Spec) {
			started := filepath.Join(t.TempDir(), "started")
			return t.Context(), testVMsSpec(t, fakeVMs(t, shellWaitFor("[ -e "+started+" ]")+"exit 0", "echo log; touch "+started+"; exec sleep 1000"), 2)
		},
		"a VM that can't start": func(t *testing.T) (context.Context, *jobv1.Spec) {
			spec := testVMsSpec(t, fakeVMs(t, "exec sleep 1000", "exit 0"), 2)
			spec.JobBinary = filepath.Join(t.TempDir(), "missing")
			return t.Context(), spec
		},
		"a VM log that can't be opened": func(t *testing.T) (context.Context, *jobv1.Spec) {
			spec := testVMsSpec(t, fakeVMs(t, "exec sleep 1000", "exit 0"), 2)
			spec.Vms[1].VmLog = filepath.Join(t.TempDir(), "missing", "vm.log")
			return t.Context(), spec
		},
		"files that can't be written": func(t *testing.T) (context.Context, *jobv1.Spec) {
			spec := testJobSpec(t, fakeConsoleVM(t, "head -c 200000 /dev/zero >&9; head -c 200000 /dev/zero; exit 0"))
			for _, path := range []string{spec.GetVms()[0].GetConsole(), spec.GetVms()[0].GetVmLog()} {
				if err := os.Symlink("/dev/full", path); err != nil {
					t.Fatal(err)
				}
			}
			return t.Context(), spec
		},
		"a cancelled job": func(t *testing.T) (context.Context, *jobv1.Spec) {
			started := filepath.Join(t.TempDir(), "started")
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			go func() {
				defer cancel()
				for ctx.Err() == nil {
					if _, err := os.Stat(started); err == nil {
						return
					}
					time.Sleep(time.Millisecond)
				}
			}()
			return ctx, testJobSpec(t, fakeConsoleVM(t, "echo console >&9; touch "+started+"; exec sleep 1000"))
		},
	}
	// The runtime's own descriptors, its poller's among them, are open
	// once a first job has run.
	warm, spec := paths["a VM that exits"](t)
	if _, logged, err := runLogged(warm, t, spec); err != nil {
		t.Fatalf("%v:\n%s", err, logged)
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			ctx, spec := path(t)
			fds := openFDs(t)
			_, logged, _ := runLogged(ctx, t, spec)
			if got := openFDs(t); got > fds {
				t.Errorf("%d descriptors are open, %d before the job:\n%s", got, fds, logged)
			}
			// A goroutine that has done its work may still be returning.
			for deadline := time.Now().Add(vmsBound); ; time.Sleep(time.Millisecond) {
				stacks := outputGoroutines()
				if stacks == "" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("goroutines of the VM's output still run:\n%s", stacks)
				}
			}
			for _, vm := range spec.GetVms() {
				for _, path := range []string{vm.GetConsole(), vm.GetVmLog()} {
					if _, err := os.Lstat(path + rewriteSuffix); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("a temporary file is left beside %s: %v", path, err)
					}
				}
			}
		})
	}
}
