// SPDX-License-Identifier: GPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
)

// fakeIsolation records the job namespaces and cgroups the agent asks for,
// and makes none: the kernel's side needs root, and a booted VM tests it
// (cmd/jobs_test.go).
type fakeIsolation struct {
	mu      sync.Mutex
	entered [][]bind
	cgroups map[string]*fakeCgroup
	// failCgroup, when set, fails every newCgroup.
	failCgroup error
	// hold, when set, holds every newCgroup until it is closed, which keeps
	// BeginJob making the job.
	hold chan struct{}
}

func (f *fakeIsolation) newCgroup(_, id string) (jobCgroup, error) {
	f.mu.Lock()
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCgroup != nil {
		return nil, f.failCgroup
	}
	if f.cgroups == nil {
		f.cgroups = map[string]*fakeCgroup{}
	}
	c := &fakeCgroup{}
	f.cgroups[id] = c
	return c, nil
}

func (f *fakeIsolation) enter(_ string, binds []bind) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entered = append(f.entered, slices.Clone(binds))
	return nil
}

func (f *fakeIsolation) enters() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.entered)
}

func (f *fakeIsolation) cgroup(id string) *fakeCgroup {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cgroups[id]
}

// fakeCgroup counts its kills and its removal. onKill, when set, is each
// kill's result, and may hang until its context ends; removeErr fails its
// removals.
type fakeCgroup struct {
	mu        sync.Mutex
	kills     int
	removed   bool
	onKill    func(context.Context) error
	removeErr error
}

func (c *fakeCgroup) fd() int { return -1 }

func (c *fakeCgroup) kill(ctx context.Context) error {
	c.mu.Lock()
	c.kills++
	onKill := c.onKill
	c.mu.Unlock()
	if onKill != nil {
		return onKill(ctx)
	}
	return nil
}

func (c *fakeCgroup) remove() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.removeErr != nil {
		return c.removeErr
	}
	c.removed = true
	return nil
}

func (c *fakeCgroup) set(onKill func(context.Context) error, removeErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onKill, c.removeErr = onKill, removeErr
}

// jobServer is testServer with a fake isolation and flusher.
func jobServer(t *testing.T) (*server, *fakeIsolation, *fakeFlusher) {
	t.Helper()
	s := testServer(t)
	iso, f := &fakeIsolation{}, &fakeFlusher{}
	s.iso, s.flusher = iso, f
	return s, iso, f
}

// beginReq is a BeginJob of job id with the workspace parent /workspace and
// an act path and temp directory of its own.
func beginReq(id string) *agentv1.BeginJobRequest {
	return &agentv1.BeginJobRequest{
		JobId: id, ActPath: "/var/run/act/" + id, TempDir: "/var/lib/runner/" + id + "/tmp", WorkdirParent: "/workspace",
	}
}

func beginJob(t *testing.T, c agentv1.AgentServiceClient, req *agentv1.BeginJobRequest) {
	t.Helper()
	if _, err := c.BeginJob(testContext(t), req); err != nil {
		t.Fatalf("BeginJob %s: %v", req.GetJobId(), err)
	}
}

func gone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still there: %v", p, err)
	}
}

// BeginJob makes the job's act path, 0777, and temp directory, 1777, with
// their missing parents, the workspace parent and /tmp the image lacks, and
// the job's private workspace and /tmp with their modes, and its cgroup.
// EndJob kills the cgroup, deletes the job's own directories, leaving the
// shared ones, removes the cgroup and syncs, freezing nothing.
func TestBeginAndEndJob(t *testing.T) {
	t.Parallel()
	s, iso, f := jobServer(t)
	c := startServer(t, s)
	beginJob(t, c, beginReq("job-1"))

	act, temp := filepath.Join(s.root, "var/run/act/job-1"), filepath.Join(s.root, "var/lib/runner/job-1/tmp")
	wantDir(t, act, 0o777)
	wantDir(t, temp, fs.ModeSticky|0o777)
	wantDir(t, filepath.Join(s.root, "workspace"), 0o755)
	wantDir(t, filepath.Join(s.root, "tmp"), fs.ModeSticky|0o777)
	private := filepath.Join(s.root, ".runner-microvm/jobs/job-1")
	wantDir(t, filepath.Join(s.root, ".runner-microvm/jobs"), 0o700)
	wantDir(t, filepath.Join(private, "workspace"), 0o755)
	wantDir(t, filepath.Join(private, "tmp"), fs.ModeSticky|0o777)
	cg := iso.cgroup("job-1")
	if cg == nil {
		t.Fatal("BeginJob made no cgroup")
	}

	if _, err := c.EndJob(testContext(t), &agentv1.EndJobRequest{JobId: "job-1"}); err != nil {
		t.Fatalf("EndJob: %v", err)
	}
	for _, p := range []string{act, temp, private} {
		gone(t, p)
	}
	wantDir(t, filepath.Join(s.root, "workspace"), 0o755)
	wantDir(t, filepath.Join(s.root, "tmp"), fs.ModeSticky|0o777)
	if cg.kills == 0 || !cg.removed {
		t.Errorf("the job's cgroup: %d kills, removed %v; want killed and removed", cg.kills, cg.removed)
	}
	if want := []string{"sync"}; !slices.Equal(f.calls, want) {
		t.Errorf("EndJob made %v, want %v: a sync, and no freeze", f.calls, want)
	}
}

// The private workspace and /tmp take the owner and mode of the image's
// own, as a scratch path does.
func TestBeginJobKeepsTheImagesModes(t *testing.T) {
	t.Parallel()
	s, _, _ := jobServer(t)
	for p, mode := range map[string]fs.FileMode{"workspace": 0o750, "tmp": fs.ModeSticky | 0o770} {
		mkdir(t, filepath.Join(s.root, p))
		if err := os.Chmod(filepath.Join(s.root, p), mode); err != nil {
			t.Fatal(err)
		}
	}
	beginJob(t, startServer(t, s), beginReq("j"))
	wantDir(t, filepath.Join(s.root, ".runner-microvm/jobs/j/workspace"), 0o750)
	wantDir(t, filepath.Join(s.root, ".runner-microvm/jobs/j/tmp"), fs.ModeSticky|0o770)
}

// A malformed BeginJob is InvalidArgument, and makes nothing.
func TestBeginJobRefusesABadRequest(t *testing.T) {
	t.Parallel()
	s, iso, _ := jobServer(t)
	c := startServer(t, s)
	for name, edit := range map[string]func(*agentv1.BeginJobRequest){
		"empty id":            func(r *agentv1.BeginJobRequest) { r.JobId = "" },
		"id with a slash":     func(r *agentv1.BeginJobRequest) { r.JobId = "a/b" },
		"id of dots":          func(r *agentv1.BeginJobRequest) { r.JobId = ".." },
		"long id":             func(r *agentv1.BeginJobRequest) { r.JobId = strings.Repeat("a", 65) },
		"relative act path":   func(r *agentv1.BeginJobRequest) { r.ActPath = "act" },
		"unclean temp dir":    func(r *agentv1.BeginJobRequest) { r.TempDir = "/var/../tmp2" },
		"root workspace":      func(r *agentv1.BeginJobRequest) { r.WorkdirParent = "/" },
		"no workspace":        func(r *agentv1.BeginJobRequest) { r.WorkdirParent = "" },
		"act path under /tmp": func(r *agentv1.BeginJobRequest) { r.ActPath = "/tmp/act" },
		"temp dir at /tmp":    func(r *agentv1.BeginJobRequest) { r.TempDir = "/tmp" },
		"workspace over /tmp": func(r *agentv1.BeginJobRequest) { r.WorkdirParent = "/tmp/w" },
		"act path in the workspace parent": func(r *agentv1.BeginJobRequest) {
			r.ActPath = "/workspace/act"
		},
		"temp dir above the workspace parent": func(r *agentv1.BeginJobRequest) {
			r.TempDir, r.WorkdirParent = "/w", "/w/workspace"
		},
		"act path above the temp dir": func(r *agentv1.BeginJobRequest) { r.ActPath = "/var/lib/runner" },
		"act path in another job's private directory": func(r *agentv1.BeginJobRequest) {
			r.ActPath = "/.runner-microvm/jobs/other/workspace"
		},
		"temp dir at the agent's directory": func(r *agentv1.BeginJobRequest) { r.TempDir = "/.runner-microvm" },
		"temp dir at the jobs' directory":   func(r *agentv1.BeginJobRequest) { r.TempDir = "/.runner-microvm/jobs" },
		"workspace parent under the agent's directory": func(r *agentv1.BeginJobRequest) {
			r.WorkdirParent = "/.runner-microvm/w"
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := beginReq("bad")
			edit(req)
			_, err := c.BeginJob(testContext(t), req)
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("BeginJob = %v, want InvalidArgument", err)
			}
		})
	}
	if entries, err := os.ReadDir(s.root); err != nil || len(entries) != 1 {
		t.Errorf("the root holds %v, %v; want only etc", entries, err)
	}
	if len(iso.cgroups) != 0 {
		t.Errorf("cgroups %v made for refused jobs", iso.cgroups)
	}
}

// A second BeginJob of a job id the agent has is AlreadyExists. One whose
// act path or temp directory exists, or whose cgroup can't be made, is
// FailedPrecondition, naming it, and leaves nothing it made behind.
func TestBeginJobFails(t *testing.T) {
	t.Parallel()
	s, iso, _ := jobServer(t)
	c := startServer(t, s)
	beginJob(t, c, beginReq("one"))
	if _, err := c.BeginJob(testContext(t), beginReq("one")); status.Code(err) != codes.AlreadyExists {
		t.Errorf("a second BeginJob of one = %v, want AlreadyExists", err)
	}

	two := beginReq("two")
	mkdir(t, filepath.Join(s.root, two.GetTempDir()))
	_, err := c.BeginJob(testContext(t), two)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "temp directory "+two.GetTempDir()+" exists") {
		t.Errorf("BeginJob with an existing temp directory = %v, want FailedPrecondition naming it", err)
	}
	gone(t, filepath.Join(s.root, two.GetActPath()))
	gone(t, filepath.Join(s.root, ".runner-microvm/jobs/two"))

	iso.failCgroup = errors.New("no cgroups here")
	three := beginReq("three")
	_, err = c.BeginJob(testContext(t), three)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no cgroups here") {
		t.Errorf("BeginJob whose cgroup fails = %v, want FailedPrecondition with its error", err)
	}
	// The parent it created for its temp directory goes too; the act
	// path's, which job one's act path is in, stays.
	for _, p := range []string{three.GetActPath(), three.GetTempDir(), "var/lib/runner/three", ".runner-microvm/jobs/three"} {
		gone(t, filepath.Join(s.root, p))
	}
	wantDir(t, filepath.Join(s.root, "var/run/act"), 0o755)
	// The failed ids are free again.
	iso.failCgroup = nil
	beginJob(t, c, three)
}

// An image's symlink that lands the act path under /tmp fails BeginJob,
// naming both, though the paths as written are apart.
func TestBeginJobRefusesAnActPathLandingUnderTmp(t *testing.T) {
	t.Parallel()
	s, _, _ := jobServer(t)
	mkdir(t, filepath.Join(s.root, "var"))
	symlink(t, "/tmp", filepath.Join(s.root, "var/run"))
	_, err := startServer(t, s).BeginJob(testContext(t), beginReq("j"))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "act path /var/run/act/j lands at /tmp/act/j and /tmp at /tmp") {
		t.Errorf("BeginJob = %v, want FailedPrecondition naming both", err)
	}
	gone(t, filepath.Join(s.root, "tmp/act/j"))
}

// An image's symlink that lands the act path in the agent's own directory
// fails BeginJob, naming both: ending the job would delete what is there.
func TestBeginJobRefusesAnActPathLandingInTheAgentsDirectory(t *testing.T) {
	t.Parallel()
	s, _, _ := jobServer(t)
	mkdir(t, filepath.Join(s.root, "var"))
	mkdir(t, filepath.Join(s.root, ".runner-microvm/jobs"))
	symlink(t, "/.runner-microvm/jobs", filepath.Join(s.root, "var/run"))
	_, err := s.BeginJob(t.Context(), beginReq("j"))
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "act path /var/run/act/j lands at /.runner-microvm/jobs/act/j and the agent's directory /.runner-microvm") {
		t.Errorf("BeginJob = %v, want FailedPrecondition naming both", err)
	}
	gone(t, filepath.Join(s.root, ".runner-microvm/jobs/act"))
}

// EndJob deletes the parents BeginJob created for the act path and temp
// directory, deepest first, while they are empty: one that holds another
// job's directory or something a step left stays, as does one the image or
// another job made.
func TestEndJobDeletesTheParentsBeginJobCreated(t *testing.T) {
	t.Parallel()
	s, _, _ := jobServer(t)
	mkdir(t, filepath.Join(s.root, "var/lib"))
	beginJob(t, startServer(t, s), beginReq("a"))
	if _, err := s.BeginJob(t.Context(), beginReq("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EndJob(t.Context(), &agentv1.EndJobRequest{JobId: "b"}); err != nil {
		t.Fatalf("EndJob b: %v", err)
	}
	gone(t, filepath.Join(s.root, "var/run/act/b"))
	gone(t, filepath.Join(s.root, "var/lib/runner/b"))
	wantDir(t, filepath.Join(s.root, "var/run/act/a"), 0o777)

	writeFile(t, filepath.Join(s.root, "var/lib/runner/a/left"))
	if _, err := s.EndJob(t.Context(), &agentv1.EndJobRequest{JobId: "a"}); err != nil {
		t.Fatalf("EndJob a: %v", err)
	}
	gone(t, filepath.Join(s.root, "var/run"))
	gone(t, filepath.Join(s.root, "var/lib/runner/a/tmp"))
	wantDir(t, filepath.Join(s.root, "var/lib/runner/a"), 0o755)
	wantDir(t, filepath.Join(s.root, "var/lib"), 0o755)
}

// endJobStuck is EndJob of job id with a context that ends once stuck is
// closed.
func endJobStuck(t *testing.T, s *server, id string, stuck <-chan struct{}) error {
	t.Helper()
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	go func() {
		select {
		case <-stuck:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, err := s.EndJob(ctx, &agentv1.EndJobRequest{JobId: id})
	return err
}

// An EndJob that fails, as its kill, its wait for the job's processes or
// calls, its sync or its cgroup's removal fails or outlasts its call,
// leaves the job ending: no call of it begins, its id stays taken, and an
// EndJob of it again ends it, deleting its directories and syncing.
func TestAFailedEndJobCanBeTriedAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// fail makes the job's EndJob fail and returns a channel closed
		// once it is stuck, or nil when it fails by itself, and what
		// lets it end.
		fail     func(t *testing.T, s *server, cg *fakeCgroup, f *fakeFlusher) (stuck <-chan struct{}, unstick func())
		wantCode codes.Code
	}{
		"kill hangs": {
			fail: func(_ *testing.T, _ *server, cg *fakeCgroup, _ *fakeFlusher) (<-chan struct{}, func()) {
				killing := make(chan struct{})
				var once sync.Once
				cg.set(func(ctx context.Context) error {
					once.Do(func() { close(killing) })
					<-ctx.Done()
					return ctx.Err()
				}, nil)
				return killing, func() { cg.set(nil, nil) }
			},
			wantCode: codes.Canceled,
		},
		"kill fails": {
			fail: func(_ *testing.T, _ *server, cg *fakeCgroup, _ *fakeFlusher) (<-chan struct{}, func()) {
				cg.set(func(context.Context) error { return errors.New("no kill") }, nil)
				return nil, func() { cg.set(nil, nil) }
			},
			wantCode: codes.FailedPrecondition,
		},
		"a call stays in flight": {
			fail: func(t *testing.T, s *server, cg *fakeCgroup, _ *fakeFlusher) (<-chan struct{}, func()) {
				_, done, err := s.jobs.use("j")
				if err != nil {
					t.Fatal(err)
				}
				killed := make(chan struct{})
				var once sync.Once
				cg.set(func(context.Context) error { once.Do(func() { close(killed) }); return nil }, nil)
				return killed, done
			},
			wantCode: codes.Canceled,
		},
		"the cgroup's removal fails": {
			fail: func(_ *testing.T, _ *server, cg *fakeCgroup, _ *fakeFlusher) (<-chan struct{}, func()) {
				cg.set(nil, errors.New("busy"))
				return nil, func() { cg.set(nil, nil) }
			},
			wantCode: codes.FailedPrecondition,
		},
		"sync hangs": {
			fail: func(_ *testing.T, _ *server, _ *fakeCgroup, f *fakeFlusher) (<-chan struct{}, func()) {
				f.holdSync, f.syncing = make(chan struct{}), make(chan struct{})
				return f.syncing, func() { close(f.holdSync) }
			},
			wantCode: codes.Canceled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, iso, f := jobServer(t)
			req := beginReq("j")
			if _, err := s.BeginJob(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			cg := iso.cgroup("j")
			stuck, unstick := tc.fail(t, s, cg, f)
			if stuck == nil {
				stuck = make(chan struct{})
			}
			if err := endJobStuck(t, s, "j", stuck); status.Code(err) != tc.wantCode {
				t.Fatalf("EndJob = %v, want %v", err, tc.wantCode)
			}
			if _, _, err := s.jobs.use("j"); status.Code(err) != codes.FailedPrecondition {
				t.Errorf("a call of the job ending = %v, want FailedPrecondition", err)
			}
			if _, err := s.BeginJob(t.Context(), req); status.Code(err) != codes.AlreadyExists {
				t.Errorf("BeginJob of the job ending = %v, want AlreadyExists", err)
			}

			unstick()
			if _, err := s.EndJob(testContext(t), &agentv1.EndJobRequest{JobId: "j"}); err != nil {
				t.Fatalf("EndJob again: %v", err)
			}
			for _, p := range []string{req.GetActPath(), req.GetTempDir(), ".runner-microvm/jobs/j"} {
				gone(t, filepath.Join(s.root, p))
			}
			cg.mu.Lock()
			removed := cg.removed
			cg.mu.Unlock()
			f.mu.Lock()
			syncs := slices.Clone(f.calls)
			f.mu.Unlock()
			if !removed || len(syncs) == 0 {
				t.Errorf("the job's cgroup removed %v, syncs %v; want removed and synced", removed, syncs)
			}
			if _, err := s.EndJob(testContext(t), &agentv1.EndJobRequest{JobId: "j"}); status.Code(err) != codes.FailedPrecondition {
				t.Errorf("EndJob of the ended job = %v, want FailedPrecondition", err)
			}
			beginJob(t, startServer(t, s), req)
		})
	}
}

// blockedCopyOutStream is a CopyOut stream whose client doesn't read: its
// first Send closes sending, and every Send blocks until the stream ends,
// as gRPC ends it once the handler returns.
type blockedCopyOutStream struct {
	grpc.ServerStream
	ctx     context.Context
	sending chan struct{}
	once    sync.Once
}

func (b *blockedCopyOutStream) Context() context.Context { return b.ctx }

func (b *blockedCopyOutStream) Send(*agentv1.CopyOutResponse) error {
	b.once.Do(func() { close(b.sending) })
	<-b.ctx.Done()
	return b.ctx.Err()
}

// EndJob ends a CopyOut of the job blocked sending to a client that
// doesn't read: the CopyOut fails with FailedPrecondition, and EndJob
// returns once the copy has ended.
func TestEndJobEndsACopyOutBlockedSending(t *testing.T) {
	t.Parallel()
	s, _, _ := jobServer(t)
	if _, err := s.BeginJob(t.Context(), beginReq("j")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "f"))
	ctx, endStream := context.WithCancel(t.Context())
	stream := &blockedCopyOutStream{ctx: ctx, sending: make(chan struct{})}
	copied := make(chan error, 1)
	go func() {
		err := s.CopyOut(&agentv1.CopyOutRequest{Path: dir, JobId: "j"}, stream)
		endStream()
		copied <- err
	}()
	select {
	case <-stream.sending:
	case err := <-copied:
		t.Fatalf("CopyOut = %v before it sent", err)
	}
	if _, err := s.EndJob(testContext(t), &agentv1.EndJobRequest{JobId: "j"}); err != nil {
		t.Fatalf("EndJob: %v", err)
	}
	if err := <-copied; status.Code(err) != codes.FailedPrecondition {
		t.Errorf("the CopyOut = %v, want FailedPrecondition", err)
	}
}

// A job's Exec runs in the job's mounts, the private workspace over the
// workspace parent and the private tmp over /tmp; one whose
// GITHUB_WORKSPACE is not under the workspace parent is a start error
// naming both, and its command never runs. One with no GITHUB_WORKSPACE,
// as the runner's own Execs, runs.
func TestJobExecChecksTheWorkspace(t *testing.T) {
	t.Parallel()
	s, iso, _ := jobServer(t)
	c := startServer(t, s)
	beginJob(t, c, beginReq("j"))
	ran := filepath.Join(t.TempDir(), "ran")

	for _, ws := range []string{"/elsewhere/o/r", "/workspaces/o/r", "workspace/o/r", "/workspace/../etc"} {
		req := sh("touch " + ran)
		req.JobId, req.Env["GITHUB_WORKSPACE"] = "j", ws
		r, err := runExec(testContext(t), t, c, req)
		if err != nil {
			t.Fatal(err)
		}
		if want := "GITHUB_WORKSPACE " + ws + " is not under the job's workspace parent /workspace"; r.startError != want {
			t.Errorf("Exec with GITHUB_WORKSPACE %s: %+v, want the start error %q", ws, r, want)
		}
		gone(t, ran)
	}
	if n := iso.enters(); n != 0 {
		t.Errorf("%d namespaces made for refused Execs", n)
	}

	for _, ws := range []string{"/workspace/o/r", "/workspace", ""} {
		req := sh("echo ran")
		req.JobId = "j"
		if ws != "" {
			req.Env["GITHUB_WORKSPACE"] = ws
		}
		r, err := runExec(testContext(t), t, c, req)
		if err != nil || r.code != 0 || r.stdout != "ran\n" {
			t.Errorf("Exec with GITHUB_WORKSPACE %q = %+v, %v; want it run", ws, r, err)
		}
	}
	private := "/.runner-microvm/jobs/j"
	want := []bind{{private + "/workspace", "/workspace"}, {private + "/tmp", "/tmp"}}
	if len(iso.entered) != 3 || !slices.Equal(iso.entered[0], want) {
		t.Errorf("the Execs' namespaces: %v, want 3 of %v", iso.entered, want)
	}
}

// A call naming a job the agent doesn't know, or one it has ended, fails
// with FailedPrecondition; EndJob does too.
func TestCallsOfAnUnknownOrEndedJob(t *testing.T) {
	t.Parallel()
	s, _, _ := jobServer(t)
	c := startServer(t, s)
	beginJob(t, c, beginReq("ended"))
	if _, err := c.EndJob(testContext(t), &agentv1.EndJobRequest{JobId: "ended"}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, id := range []string{"unknown", "ended"} {
		req := sh("true")
		req.JobId = id
		if _, err := runExec(testContext(t), t, c, req); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("Exec of job %s = %v, want FailedPrecondition", id, err)
		}
		in, err := c.CopyIn(testContext(t))
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Send(&agentv1.CopyInRequest{Destination: dir, JobId: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := in.CloseAndRecv(); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("CopyIn of job %s = %v, want FailedPrecondition", id, err)
		}
		out, err := c.CopyOut(testContext(t), &agentv1.CopyOutRequest{Path: dir, JobId: id})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.Recv(); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("CopyOut of job %s = %v, want FailedPrecondition", id, err)
		}
		if _, err := c.EndJob(testContext(t), &agentv1.EndJobRequest{JobId: id}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("EndJob of job %s = %v, want FailedPrecondition", id, err)
		}
	}
}

// An EndJob arriving while BeginJob still makes the job waits for the
// begin: once it has made the job, the EndJob ends it, leaving nothing; once
// it has failed, the EndJob fails as for an unknown job; and one whose call
// ends first fails with its context, leaving the job to a later EndJob.
func TestEndJobWaitsForTheBeginMakingTheJob(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		beginFails bool
		cancel     bool
		wantCode   codes.Code
	}{
		"the begin succeeds":           {wantCode: codes.OK},
		"the begin fails":              {beginFails: true, wantCode: codes.FailedPrecondition},
		"the EndJob's call ends first": {cancel: true, wantCode: codes.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, iso, _ := jobServer(t)
				iso.hold = make(chan struct{})
				if tc.beginFails {
					iso.failCgroup = errors.New("no cgroups here")
				}
				req := beginReq("j")
				begun := make(chan error, 1)
				go func() {
					_, err := s.BeginJob(t.Context(), req)
					begun <- err
				}()
				synctest.Wait()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ended := make(chan error, 1)
				go func() {
					_, err := s.EndJob(ctx, &agentv1.EndJobRequest{JobId: "j"})
					ended <- err
				}()
				synctest.Wait()
				select {
				case err := <-ended:
					t.Fatalf("EndJob returned while BeginJob was making the job: %v", err)
				default:
				}
				if tc.cancel {
					cancel()
					if err := <-ended; status.Code(err) != tc.wantCode {
						t.Errorf("EndJob = %v, want %v", err, tc.wantCode)
					}
				}
				close(iso.hold)
				if err := <-begun; (err != nil) != tc.beginFails {
					t.Fatalf("BeginJob = %v", err)
				}
				if tc.cancel {
					// The job is begun, and a later EndJob ends it.
					if _, err := s.EndJob(t.Context(), &agentv1.EndJobRequest{JobId: "j"}); err != nil {
						t.Fatalf("a later EndJob: %v", err)
					}
				} else if err := <-ended; status.Code(err) != tc.wantCode {
					t.Fatalf("EndJob = %v, want %v", err, tc.wantCode)
				}
				for _, p := range []string{req.GetActPath(), req.GetTempDir(), ".runner-microvm/jobs/j"} {
					gone(t, filepath.Join(s.root, p))
				}
				if cg := iso.cgroup("j"); cg != nil && !cg.removed {
					t.Error("the job's cgroup stayed")
				}
				s.jobs.mu.Lock()
				defer s.jobs.mu.Unlock()
				if len(s.jobs.jobs) != 0 || len(s.jobs.begins) != 0 {
					t.Errorf("the agent still has jobs %v, begins %v", s.jobs.jobs, s.jobs.begins)
				}
			})
		})
	}
}

// Calls that name no job run as before any job existed, also while one
// does: in the agent's own namespace, with no workspace check.
func TestCallsOfNoJob(t *testing.T) {
	t.Parallel()
	s, iso, _ := jobServer(t)
	c := startServer(t, s)
	beginJob(t, c, beginReq("j"))
	req := sh("echo ran")
	req.Env["GITHUB_WORKSPACE"] = "/elsewhere"
	if r, err := runExec(testContext(t), t, c, req); err != nil || r.code != 0 || r.stdout != "ran\n" {
		t.Errorf("Exec of no job = %+v, %v", r, err)
	}
	dir := t.TempDir()
	in, err := c.CopyIn(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Send(&agentv1.CopyInRequest{Destination: filepath.Join(dir, "in")}); err != nil {
		t.Fatal(err)
	}
	if _, err := in.CloseAndRecv(); err != nil {
		t.Errorf("CopyIn of no job: %v", err)
	}
	out, err := c.CopyOut(testContext(t), &agentv1.CopyOutRequest{Path: filepath.Join(dir, "in")})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := out.Recv(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("CopyOut of no job: %v", err)
		}
	}
	if n := iso.enters(); n != 0 {
		t.Errorf("calls of no job made %d namespaces", n)
	}
}

// EndJob ends the job's calls in flight: an Exec whose command runs on, and
// a CopyIn waiting for its next chunk. It returns once they have ended.
func TestEndJobEndsItsCallsInFlight(t *testing.T) {
	t.Parallel()
	s, _, _ := jobServer(t)
	var exited atomic.Bool
	s.execExited = func() { exited.Store(true) }
	c := startServer(t, s)
	beginJob(t, c, beginReq("j"))

	type execResult struct {
		r   result
		err error
	}
	execDone := make(chan execResult, 1)
	running := filepath.Join(t.TempDir(), "running")
	go func() {
		req := sh("touch " + running + "; exec sleep 1000")
		req.JobId = "j"
		r, err := runExec(testContext(t), t, c, req)
		execDone <- execResult{r, err}
	}()
	waitFor(t, func() bool { _, err := os.Stat(running); return err == nil })
	in, err := c.CopyIn(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Send(&agentv1.CopyInRequest{Destination: t.TempDir(), JobId: "j", Chunk: []byte("a partial tar")}); err != nil {
		t.Fatal(err)
	}
	// The copy is in flight once a call of the job counts it.
	waitFor(t, func() bool {
		s.jobs.mu.Lock()
		defer s.jobs.mu.Unlock()
		return countCalls(s.jobs.jobs["j"]) == 2
	})

	if _, err := c.EndJob(testContext(t), &agentv1.EndJobRequest{JobId: "j"}); err != nil {
		t.Fatalf("EndJob: %v", err)
	}
	if !exited.Load() {
		t.Error("EndJob returned before the Exec in flight ended")
	}
	if x := <-execDone; x.err != nil || x.r.code != 128+int32(syscall.SIGKILL) {
		t.Errorf("the Exec in flight = %+v, %v; want killed", x.r, x.err)
	}
	if _, err := in.CloseAndRecv(); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("the CopyIn in flight = %v, want FailedPrecondition", err)
	}
}

// countCalls is how many calls of j are in flight.
func countCalls(j *job) int {
	if j == nil {
		return 0
	}
	return j.calls
}

// waitFor fails t unless cond holds within 30 s, asking at first every
// millisecond.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for pause := time.Millisecond; !cond(); pause = min(2*pause, 100*time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not within 30 s")
		}
		time.Sleep(pause)
	}
}

// The real isolation, as root on the host: a thread that enters a job's
// namespace sees the job's source over its target, and the rest of the
// process doesn't.
func TestKernelIsolationAsRoot(t *testing.T) {
	t.Parallel()
	if os.Getuid() != 0 {
		t.Skip("makes a mount namespace: runs only as root")
	}
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
	mkdir(t, source)
	mkdir(t, target)
	writeFile(t, filepath.Join(source, "private"))
	seen := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := (kernelIsolation{}).enter("/", []bind{{source, target}}); err != nil {
			seen <- err
			return
		}
		_, err := os.Stat(filepath.Join(target, "private"))
		seen <- err
	}()
	if err := <-seen; err != nil {
		t.Fatalf("in the namespace: %v", err)
	}
	gone(t, filepath.Join(target, "private"))
}
