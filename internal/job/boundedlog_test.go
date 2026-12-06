// SPDX-License-Identifier: GPL-3.0-or-later

package job

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/logging"
)

// testBound is a bound small enough for a test to pass many times over.
const testBound = 4 << 10

// lockedBuffer is a log a test reads while goroutines still write it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// testLog returns a job process log, and what it holds.
func testLog() (*slog.Logger, *lockedBuffer) {
	var buf lockedBuffer
	return logging.New(&buf, "test", new(slog.LevelVar)), &buf
}

// openTestLog opens a log file held to bound bytes in a fresh directory,
// closed on cleanup.
func openTestLog(t *testing.T, bound int64) (*boundedLog, *lockedBuffer) {
	t.Helper()
	log, logged := testLog()
	b, err := openBoundedLog(filepath.Join(t.TempDir(), "console"), bound, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, logged
}

// mustWrite writes p to b, whose Write never fails.
func mustWrite(t *testing.T, b *boundedLog, p string) {
	t.Helper()
	if n, err := b.Write([]byte(p)); n != len(p) || err != nil {
		t.Fatalf("Write = %d, %v; want %d and no error, whatever became of the output", n, err, len(p))
	}
}

// readLog returns the log file's contents, as a reader that opens it by path
// sees them.
func readLog(t *testing.T, b *boundedLog) string {
	t.Helper()
	got, err := os.ReadFile(b.path)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// noRewriteFile fails t if b's temporary file is there.
func noRewriteFile(t *testing.T, b *boundedLog) {
	t.Helper()
	if _, err := os.Lstat(b.path + rewriteSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the rewrite's temporary file is left beside the log file: %v", err)
	}
}

// numbered is lines first to last of a stream of numbered lines.
func numbered(first, last int) string {
	var s strings.Builder
	for i := first; i <= last; i++ {
		fmt.Fprintf(&s, "line %06d\n", i)
	}
	return s.String()
}

// A file below its bound holds everything written, with no marker line.
func TestBoundedLogKeepsEverythingBelowItsBound(t *testing.T) {
	t.Parallel()
	b, logged := openTestLog(t, testBound)
	want := numbered(1, 100)
	mustWrite(t, b, want[:500])
	mustWrite(t, b, want[500:])
	if got := readLog(t, b); got != want {
		t.Errorf("the file holds %q, want everything written", got)
	}
	noRewriteFile(t, b)
	if logged.String() != "" {
		t.Errorf("logged:\n%s", logged)
	}
}

// A file written without end never passes its bound: once it is there it
// is rewritten as the marker line and its newest half, from a line boundary,
// and carries on, with no temporary file left beside it.
func TestBoundedLogKeepsItsNewestHalf(t *testing.T) {
	t.Parallel()
	b, logged := openTestLog(t, testBound)
	const lines = 5000
	stream := numbered(1, lines)
	marker := dropMarker(testBound)
	rewrites, before := 0, 0
	// In writes of a size that divides neither a line nor the bound.
	for rest := stream; rest != ""; {
		n := min(len(rest), 700)
		mustWrite(t, b, rest[:n])
		rest = rest[n:]
		written := stream[:len(stream)-len(rest)]
		got := readLog(t, b)
		noRewriteFile(t, b)
		if len(got) > testBound {
			t.Fatalf("the file holds %d bytes, past its bound of %d", len(got), testBound)
		}
		body, rewritten := strings.CutPrefix(got, marker)
		if !rewritten {
			if got != written {
				t.Fatalf("a file never at its bound holds %q, want everything written", got)
			}
			before = len(got)
			continue
		}
		if !strings.HasSuffix(written, body) {
			t.Fatalf("after the marker the file holds %q, want the newest output", body)
		}
		if !strings.HasPrefix(body, "line ") {
			t.Fatalf("the kept output starts %q, want a line's start", body[:min(len(body), 20)])
		}
		// A write that shrank the file rewrote it: the write's start
		// filled the old file to its bound, and the rest of it follows
		// the half the rewrite kept.
		if len(got) < before+n {
			rewrites++
			kept := len(body) - (n - (testBound - before))
			if most := testBound/2 - len(marker); kept > most || kept <= most-len(numbered(1, 1)) {
				t.Fatalf("a rewrite kept %d bytes, want half the bound of %d less the marker and at most a line", kept, testBound)
			}
		}
		before = len(got)
	}
	if rewrites < 10 {
		t.Errorf("saw %d rewrites, want one each time the file reached its bound", rewrites)
	}
	if got := readLog(t, b); !strings.HasSuffix(got, numbered(lines, lines)) || strings.Count(got, marker) != 1 {
		t.Errorf("the file ends %q with %d marker lines, want the last line written and one marker", got[len(got)-30:], strings.Count(got, marker))
	}
	if logged.String() != "" {
		t.Errorf("logged:\n%s", logged)
	}
}

// Output with no line boundary where its newest half starts is cut where
// the marker and it make half the bound, and a single write larger than the
// bound still leaves its end.
func TestBoundedLogWithoutLines(t *testing.T) {
	t.Parallel()
	b, _ := openTestLog(t, testBound)
	marker := dropMarker(testBound)
	mustWrite(t, b, strings.Repeat("a", testBound))
	mustWrite(t, b, "b")
	if got, want := readLog(t, b), marker+strings.Repeat("a", testBound/2-len(marker))+"b"; got != want {
		t.Fatalf("the file holds %d bytes ending %q, want half the bound, the marker in it, and the new byte", len(got), got[len(got)-10:])
	}
	// A newline that ends the file is no line boundary to keep from.
	big := strings.Repeat("c", 3*testBound) + "the end\n"
	mustWrite(t, b, big)
	got := readLog(t, b)
	if len(got) > testBound || !strings.HasPrefix(got, marker) || !strings.HasSuffix(got, "ccc"+"the end\n") {
		t.Fatalf("the file holds %d bytes, starting %q and ending %q; want the marker and the write's end, within %d",
			len(got), got[:20], got[len(got)-12:], testBound)
	}
	noRewriteFile(t, b)
}

// A stream whose only newline comes just before the bound, a progress line
// redrawn with carriage returns and then an error, still keeps its newest
// half: a line boundary is looked for only where the half starts, so the
// file isn't cut down to its last line, and the VMExited's tail, the file's
// last tailBytes, shows no marker.
func TestBoundedLogKeepsItsNewestHalfBeforeALateNewline(t *testing.T) {
	t.Parallel()
	const last = "\nfatal: the service gave up\n"
	// At a small bound and at 16 MiB, what a VM's files are held to.
	for _, bound := range []int64{testBound, 16 << 20} {
		t.Run(strconv.FormatInt(bound, 10), func(t *testing.T) {
			t.Parallel()
			b, logged := openTestLog(t, bound)
			marker := dropMarker(bound)
			progress := strings.Repeat("downloading\r", int(bound)/12+1)[:int(bound)-len(last)]
			mustWrite(t, b, progress+last)
			// The file is at its bound: the next write rewrites it.
			mustWrite(t, b, "x")
			got := readLog(t, b)
			if want := int(bound)/2 + 1; len(got) != want {
				t.Fatalf("the file holds %d bytes, want the marker and its newest output, half the bound together, and the new byte, %d", len(got), want)
			}
			if want := (progress + last)[int(bound)/2+len(marker):] + "x"; got != marker+want {
				t.Errorf("after the marker the file holds something other than the newest output, cut mid-line; it ends %q", got[len(got)-40:])
			}
			if end := got[max(len(got)-tailBytes, len(marker)):]; bound > testBound && (len(end) != tailBytes || strings.Contains(end, marker[:20])) {
				t.Errorf("the file's last %d bytes, a tail, reach back to the marker line", tailBytes)
			}
			noRewriteFile(t, b)
			if logged.String() != "" {
				t.Errorf("logged:\n%s", logged)
			}
		})
	}
}

// A line boundary is taken only from the start of the newest half: a
// newline lineWindow or more into it, or a quarter of the half at a bound
// too small for that, is too far, and the output is cut mid-line; one just
// short of that starts the kept output.
func TestBoundedLogLineWindow(t *testing.T) {
	t.Parallel()
	for _, bound := range []int64{testBound, 16 * lineWindow} {
		marker := dropMarker(bound)
		half := int(bound)/2 - len(marker)
		window := min(lineWindow, half/4)
		for _, tc := range []struct {
			name string
			at   int // the newline's place in the newest half
			keep int // what a rewrite keeps of it
		}{
			{"the byte before the half", -1, half},
			{"the last byte of the window", window - 2, half - window + 1},
			{"the byte after the window", window - 1, half},
		} {
			t.Run(strconv.FormatInt(bound, 10)+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				b, _ := openTestLog(t, bound)
				full := []byte(strings.Repeat("a", int(bound)))
				full[int(bound)-half+tc.at] = '\n'
				mustWrite(t, b, string(full))
				mustWrite(t, b, "x")
				if got, want := readLog(t, b), marker+string(full[int(bound)-tc.keep:])+"x"; got != want {
					t.Fatalf("a rewrite kept %d bytes after the marker, want %d", len(got)-len(marker)-1, tc.keep)
				}
			})
		}
	}
}

// A file that already holds output is appended to, and its bound counts
// what it held.
func TestBoundedLogAppendsToWhatTheFileHolds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "vm.log")
	old := numbered(1, 400)
	if err := os.WriteFile(path, []byte(old[:testBound-100]), 0o600); err != nil {
		t.Fatal(err)
	}
	log, _ := testLog()
	b, err := openBoundedLog(path, testBound, log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	mustWrite(t, b, "appended\n")
	if got := readLog(t, b); got != old[:testBound-100]+"appended\n" {
		t.Fatalf("the file holds %q, want what it held and the new line", got)
	}
	mustWrite(t, b, numbered(401, 420))
	if got := readLog(t, b); len(got) > testBound || !strings.HasPrefix(got, dropMarker(testBound)) || !strings.HasSuffix(got, numbered(420, 420)) {
		t.Fatalf("the file holds %d bytes: %q; want the marker and the newest lines within %d", len(got), got, testBound)
	}
}

// An operator who empties the file gets a file that fills to its bound
// again before anything is dropped.
func TestBoundedLogEmptiedFromOutside(t *testing.T) {
	t.Parallel()
	b, logged := openTestLog(t, testBound)
	mustWrite(t, b, strings.Repeat("x", testBound-1)+"\n")
	if err := os.Truncate(b.path, 0); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, b, "after\n")
	if got := readLog(t, b); got != "after\n" {
		t.Errorf("the file holds %q, want only the line written since it was emptied", got)
	}
	if logged.String() != "" {
		t.Errorf("logged:\n%s", logged)
	}
}

// A reader that opens the file by path while it is written and rewritten
// sees the whole old file or the whole new one: output in order, after the
// marker line or from the stream's start, never part of a rewrite.
func TestBoundedLogReadersSeeWholeFiles(t *testing.T) {
	t.Parallel()
	b, _ := openTestLog(t, testBound)
	const lines = 20000
	stream := numbered(1, lines)
	marker := dropMarker(testBound)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(done)
		for rest := stream; rest != ""; {
			n := min(len(rest), 300)
			if _, err := b.Write([]byte(rest[:n])); err != nil {
				t.Errorf("Write: %v", err)
				return
			}
			rest = rest[n:]
		}
	})
	reads, rewritten := 0, 0
	for running := true; running; reads++ {
		select {
		case <-done:
			running = false
		default:
		}
		got, err := os.ReadFile(b.path)
		if err != nil {
			t.Fatalf("a reader could not open the file: %v", err)
		}
		body, cut := strings.CutPrefix(string(got), marker)
		switch {
		case cut:
			rewritten++
			if !strings.HasPrefix(body, "line ") || !strings.Contains(stream, body) {
				t.Fatalf("after the marker a reader saw %q, want output in order from a line's start", body)
			}
		case !strings.HasPrefix(stream, body):
			t.Fatalf("a reader saw %q, want the stream's start or a marker line", body[:min(len(body), 80)])
		}
	}
	wg.Wait()
	if rewritten == 0 {
		t.Errorf("none of %d reads saw a rewritten file", reads)
	}
}

// A write that fails, as every write to a full filesystem does, is dropped
// and reported written, with one line in the job process log however many
// fail.
func TestBoundedLogDropsWhatItCantWrite(t *testing.T) {
	t.Parallel()
	log, logged := testLog()
	// Every write to /dev/full fails with ENOSPC.
	b, err := openBoundedLog("/dev/full", testBound, log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	now := time.Unix(1000, 0)
	b.now = func() time.Time { return now }
	for range 5 {
		mustWrite(t, b, "lost\n")
		now = now.Add(2 * logRetry)
	}
	got := logged.String()
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") || !strings.Contains(got, "file=/dev/full") || !strings.Contains(got, "no space left on device") {
		t.Errorf("the job process log holds, want one warning naming the file and the error:\n%s", got)
	}
}

// A rewrite that fails leaves the file as it was and no temporary file:
// output is dropped, with one line in the job process log, until a write
// works again, which is tried only once logRetry has passed.
func TestBoundedLogSurvivesAFailedRewrite(t *testing.T) {
	t.Parallel()
	b, logged := openTestLog(t, testBound)
	now := time.Unix(1000, 0)
	b.now = func() time.Time { return now }
	full := numbered(1, testBound/len(numbered(1, 1)))
	full += strings.Repeat("x", testBound-len(full)-1) + "\n"
	mustWrite(t, b, full)
	// The temporary file can't be made where a directory is, whoever
	// runs the test.
	tmp := b.path + rewriteSuffix
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, b, "lost 1\n")
	if got := readLog(t, b); got != full {
		t.Fatalf("after a failed rewrite the file holds %d bytes, want it as it was", len(got))
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	// The file would take a write again, but none is tried yet.
	now = now.Add(logRetry - time.Millisecond)
	mustWrite(t, b, "lost 2\n")
	if got := readLog(t, b); got != full {
		t.Fatalf("a write within %v of a failed one changed the file", logRetry)
	}
	now = now.Add(time.Millisecond)
	mustWrite(t, b, "kept\n")
	got := readLog(t, b)
	if !strings.HasPrefix(got, dropMarker(testBound)+"line ") || !strings.HasSuffix(got, "x\nkept\n") || strings.Contains(got, "lost") || len(got) > testBound {
		t.Fatalf("once writes work again the file holds %q, want the marker, its newest half and the new line", got)
	}
	noRewriteFile(t, b)
	// A second failure is not logged again.
	mustWrite(t, b, strings.Repeat("y", testBound))
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, b, "lost 3\n")
	if l := logged.String(); strings.Count(l, "\n") != 1 || !strings.Contains(l, "level=WARN") || !strings.Contains(l, "file="+b.path) {
		t.Errorf("the job process log holds, want one warning naming the file:\n%s", l)
	}
}

// boundedLog is what a copy writes to: a Write that reported an error or a
// short count would end the copy and leave the pipe to fill.
var _ io.Writer = (*boundedLog)(nil)

// The test-only bound is the shipped one unless a build sets it, and then
// a count of bytes no smaller than a rewritten file needs.
func TestParseLogBound(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]int64{"": logBound, "1024": 1024, "262144": 256 << 10} {
		if got, err := parseLogBound(s); err != nil || got != want {
			t.Errorf("parseLogBound(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	for _, s := range []string{"16MiB", "1023", "0", "-1", " 4096"} {
		if got, err := parseLogBound(s); err == nil || !strings.Contains(err.Error(), "test-only log bound") {
			t.Errorf("parseLogBound(%q) = %d, %v; want an error naming the test-only log bound", s, got, err)
		}
	}
	if testLogBound != "" {
		t.Errorf("testLogBound is %q in a build that sets none", testLogBound)
	}
}
