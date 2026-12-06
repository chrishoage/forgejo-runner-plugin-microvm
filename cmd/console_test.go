// SPDX-License-Identifier: GPL-3.0-or-later

//go:build kvm

package cmd_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
)

// consoleBound is what the test's own build of the job binary holds a
// console file to (internal/job's testLogBound), in place of the shipped
// 16 MiB: libkrun's console takes a guest's output well under 1 MiB a
// second, so a guest writing past the shipped bound would take most of a
// minute. The shipped bound has a test of its own, on a VM child that
// writes as fast as a pipe takes it (internal/job's
// TestRunBoundsAVMsOutput).
const consoleBound = 256 << 10

// consoleMarker is the line a console file that reached consoleBound starts
// with (internal/job's dropMarker).
const consoleMarker = "[runner-microvm: earlier output was dropped: this file is held to 262144 bytes, and keeps its newest half]"

// consoleLineWindow is the most a rewrite drops of the newest half it keeps
// to start it on a line boundary (internal/job's lineWindow).
const consoleLineWindow = 4 << 10

// A VM whose service writes its console past the bound, three times over,
// and then exits, on the built job binary and libkrun, which writes the
// console to the job process's pipe: the console file on the host never
// passes the bound while the VM runs, nor one and a half times it with the
// half a rewrite holds beside it; once the VM has stopped it starts with
// the marker line and holds the service's newest output, whole lines up to
// its last; and the VMExited's console tail is the end of the file, the
// service's last line in it, though the service wrote it just before it
// stopped the VM (#159).
func TestConsoleIsBounded(t *testing.T) {
	t.Parallel()
	spec := vmsSpec(t, "console")
	jobBin, err := goBuild(module+"/cmd/runner-microvm-job", "-ldflags", "-X "+module+"/internal/job.testLogBound="+strconv.Itoa(consoleBound))
	if err != nil {
		t.Fatal(err)
	}
	spec.JobBinary = jobBin
	const line = "the service says the same thing again and again"
	lines := 3 * consoleBound / (len(line) + 1)
	withService(t, spec, 0, &agentv1.Service{
		Argv: []string{"sh", "-c", `yes "$1" | head -n "$2"; echo "the service ends here"; exit 3`, "sh", line, strconv.Itoa(lines)},
	})
	j := launchVMs(t, spec)
	console := spec.GetVms()[0].GetConsole()

	// The sizes of the file and of a rewrite's temporary file beside it,
	// watched while the VM runs.
	stop, watched := make(chan struct{}), make(chan error, 1)
	go func() {
		size := func(path string) int64 {
			fi, err := os.Lstat(path)
			if err != nil {
				return 0
			}
			return fi.Size()
		}
		for {
			file, beside := size(console), size(console+".tmp")
			switch {
			case file > consoleBound:
				watched <- errors.New("the console file holds " + strconv.FormatInt(file, 10) + " bytes")
				return
			case file+beside > consoleBound+consoleBound/2:
				watched <- errors.New("the console file and its rewrite hold " + strconv.FormatInt(file+beside, 10) + " bytes")
				return
			}
			select {
			case <-stop:
				watched <- nil
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), vmsEventBound)
	defer cancel()
	if err := j.agents[0].StartService(ctx, nil); err != nil {
		t.Fatalf("StartService: %v", err)
	}
	x := j.next(t).GetVmExited()
	close(stop)
	if err := <-watched; err != nil {
		t.Errorf("while the VM ran, %v; the bound is %d", err, consoleBound)
	}
	if x == nil || x.GetVm() != 0 || x.GetExitCode() != 3 {
		t.Fatalf("event = %v, want VM 0's VMExited with the service's exit code, 3", x)
	}
	b, err := os.ReadFile(console)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.ReplaceAll(string(b), "\r\n", "\n")
	// A rewrite as the guest's stream ends leaves half the bound less
	// what it dropped to start on a line boundary.
	if len(b) > consoleBound || len(b) <= consoleBound/2-consoleLineWindow {
		t.Errorf("the console file holds %d bytes, want its newest half or more, less the %d a rewrite may drop for a line boundary, within %d",
			len(b), consoleLineWindow, consoleBound)
	}
	marker, body, _ := strings.Cut(got, "\n")
	if marker != consoleMarker {
		t.Fatalf("the console file starts %q, want the marker line %q", marker, consoleMarker)
	}
	// From a line's start, the service's lines whole, then its last one
	// and the agent's own about the service's exit.
	output, rest, ok := strings.Cut(body, "the service ends here\n")
	if !ok || strings.ReplaceAll(output, line+"\n", "") != "" {
		t.Errorf("after the marker the console file holds something other than whole lines %q and then the service's last line; it ends:\n%s",
			line, got[len(got)-min(len(got), 600):])
	}
	if !strings.Contains(rest, `msg="service exited"`) {
		t.Errorf("after the service's last line the console holds %q, want the agent's line about its exit", rest)
	}
	// The tail is the file's end, less a character the cut split.
	tail := x.GetConsoleTail()
	if len(tail) < 4096-utf8.UTFMax || !strings.HasSuffix(string(b), tail) || !strings.Contains(tail, "the service ends here") {
		t.Errorf("VMExited's console tail is %d bytes, want the end of the console file, the service's last line in it:\n%s", len(tail), tail)
	}
	if _, err := os.Lstat(console + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a temporary file is left beside the console file: %v", err)
	}
	select {
	case <-j.proc.Exited:
	case <-time.After(vmsEventBound):
		t.Fatalf("the job process still runs %v after its VM stopped", vmsEventBound)
	}
}
