// SPDX-License-Identifier: GPL-3.0-or-later

package job

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"time"
)

// logBound is the most a VM's console file or VM log file holds: a guest
// can write either without end, and the state filesystem they are on also
// holds the image cache and every other job's scratch disk (#159).
const logBound = 16 << 20

// testLogBound is the bound, in bytes, that a test's own build of the job
// binary sets with -ldflags -X, so that a test whose guest writes its
// console past the bound needn't push 16 MiB through libkrun's console,
// which takes it well under 1 MiB a second. It is empty in every shipped
// binary, which has no config key or flag for it.
var testLogBound string

// minLogBound is the least a test-only bound may be: far above the marker
// line's length, which a rewritten file starts with.
const minLogBound = 1 << 10

// parseLogBound returns testLogBound's bound, or logBound when it is empty.
func parseLogBound(s string) (int64, error) {
	if s == "" {
		return logBound, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("the test-only log bound: %w", err)
	}
	if n < minLogBound {
		return 0, fmt.Errorf("the test-only log bound %q is below %d bytes", s, minLogBound)
	}
	return n, nil
}

// logRetry is how long a boundedLog drops output after a failed write
// before it tries the file again: a full filesystem fails every write, and
// a failed rewrite has copied up to half the bound first.
const logRetry = time.Second

// lineWindow is how far into its file's newest half a rewrite looks for a
// line boundary to start the kept output on. A boundary further in is not
// worth what it would drop: output whose only newline is near its end, a
// progress line redrawn with carriage returns, would keep only its last
// line. 4 KiB is more than a log line takes, and nothing against half the
// bound.
const lineWindow = 4 << 10

// rewriteSuffix names the temporary file a rewrite makes beside its file.
const rewriteSuffix = ".tmp"

// boundedLog is a console file or a VM log file, held to bound bytes: the
// job process is its only writer, from one goroutine. Once the file is at
// its bound, the next write first rewrites it as its newest half: a marker
// line and the newest output, half the bound together, less up to
// lineWindow where that starts it on a line boundary.
//
// Write never fails. Its caller is the copy that drains a VM's pipe, and a
// copy that stopped would block the guest's console writes, and its agent
// with them: output the file can't take is dropped, the first time with one
// line in the job process log.
type boundedLog struct {
	path  string
	bound int64
	log   *slog.Logger
	now   func() time.Time

	f *os.File
	// size is the file's size, as the job process's own writes leave it.
	size int64
	// warned is set once a failed write has been logged.
	warned bool
	// retry is when a write is next tried, after one failed; zero while
	// writes succeed.
	retry time.Time
}

// openBoundedLog opens the log file at path, creating it, to append to what
// it holds. bound is at least minLogBound.
func openBoundedLog(path string, bound int64, log *slog.Logger) (*boundedLog, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // G304: a log file the plugin named in the spec
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &boundedLog{path: path, bound: bound, log: log, now: time.Now, f: f, size: fi.Size()}, nil
}

// Write appends p to the file, keeping it within its bound, and reports all
// of p written whatever happened to it.
func (b *boundedLog) Write(p []byte) (int, error) {
	if !b.retry.IsZero() {
		if b.now().Before(b.retry) {
			return len(p), nil
		}
		b.retry = time.Time{}
	}
	if err := b.write(p); err != nil {
		b.retry = b.now().Add(logRetry)
		if !b.warned {
			b.warned = true
			b.log.Warn("a write to a VM's log file failed: output is dropped while writes fail", "file", b.path, "err", err)
		}
	}
	return len(p), nil
}

// write appends p, rewriting the file whenever it is at its bound.
func (b *boundedLog) write(p []byte) error {
	for len(p) > 0 {
		if b.size >= b.bound {
			if err := b.rewrite(); err != nil {
				return err
			}
		}
		n := min(int64(len(p)), b.bound-b.size)
		w, err := b.f.Write(p[:n])
		b.size += int64(w)
		if err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// rewrite replaces the file with a marker line and its newest output, half
// the bound together: it writes them to a temporary file beside it and
// renames that over it, so a reader that opens the file by path sees the
// old file or the new one, never part of one, and appends carry on in the
// new file. The two files together never pass one and a half times the
// bound. A rewrite that fails leaves the file as it was and deletes its
// temporary file. Nothing is synced to disk: a log file is a debugging aid.
func (b *boundedLog) rewrite() (err error) {
	// An operator may have emptied the file since: its size is what it
	// holds now, and a file below its bound again needs no rewrite.
	fi, err := b.f.Stat()
	if err != nil {
		return err
	}
	if b.size = fi.Size(); b.size < b.bound {
		return nil
	}
	marker := dropMarker(b.bound)
	from, err := b.newest(b.bound/2 - int64(len(marker)))
	if err != nil {
		return err
	}
	tmp := b.path + rewriteSuffix
	// Truncated: an earlier job process killed in its rewrite left one.
	t, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0o600) //nolint:gosec // G304: beside a log file the plugin named in the spec
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = t.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := t.WriteString(marker); err != nil {
		return err
	}
	kept, err := io.Copy(t, io.NewSectionReader(b.f, from, b.size-from))
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, b.path); err != nil {
		return err
	}
	_ = b.f.Close()
	b.f, b.size = t, int64(len(marker))+kept
	return nil
}

// newest is the offset the kept output starts at: where the file's newest
// n bytes do, or after the first newline within lineWindow of there, so the
// kept output starts on a line boundary when one is near, and is cut
// mid-line otherwise. A bound too small for lineWindow, a test's, looks in
// the first quarter of them. So a rewrite keeps more than n less the window.
func (b *boundedLog) newest(n int64) (int64, error) {
	n = max(n, 0)
	half := b.size - n
	if half <= 0 {
		return 0, nil
	}
	// From the byte before them: a newline there makes them start on a
	// line boundary as they are.
	buf := make([]byte, min(lineWindow, n/4))
	r, err := b.f.ReadAt(buf, half-1)
	if i := bytes.IndexByte(buf[:r], '\n'); i >= 0 {
		return half + int64(i), nil
	}
	// A file an operator cut short meanwhile has no boundary to find.
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	return half, nil
}

// Close closes the file.
func (b *boundedLog) Close() error { return b.f.Close() }

// dropMarker is the first line of a file that was rewritten: it says that
// earlier output was dropped and what the file is held to.
func dropMarker(bound int64) string {
	held := fmt.Sprintf("%d bytes", bound)
	if bound >= 1<<20 && bound%(1<<20) == 0 {
		held = fmt.Sprintf("%d MiB", bound>>20)
	}
	return "[runner-microvm: earlier output was dropped: this file is held to " + held + ", and keeps its newest half]\n"
}
