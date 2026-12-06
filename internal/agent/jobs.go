// SPDX-License-Identifier: GPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/secret"
)

// agentDir is the agent's own directory in the job's root, which no job's
// directories may be at, under or above.
const agentDir = "/.runner-microvm"

// jobsDir is where the agent keeps each job's private workspace and /tmp in
// the job's root, under the job's id: in the overlay, so on the scratch
// disk, beside the agent's own files.
const jobsDir = agentDir + "/jobs"

// tmpDir is the /tmp each of a job's calls sees private.
const tmpDir = "/tmp"

// jobIDPattern is what a job id may be: it names the job's cgroup and its
// private directories, so it is one path component.
var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// job is one job the agent keeps apart from the VM's others, from BeginJob
// to EndJob.
type job struct {
	id string
	// workdirParent is the runner's container.workdir_parent, as BeginJob
	// named it, which every GITHUB_WORKSPACE of the job is under.
	workdirParent string
	// leaves are where the job's own directories landed in the job's root,
	// which EndJob deletes with everything under them: its act path, its
	// temp directory and jobsDir/<id>, holding its private workspace and
	// tmp.
	leaves []string
	// parents are the missing parents BeginJob created for the act path
	// and temp directory, where they landed, parents first, which EndJob
	// deletes deepest first while they are empty.
	parents []string
	// binds are the mounts each of the job's calls gets in its own mount
	// namespace: the private workspace over the workspace parent, the
	// private tmp over /tmp.
	binds  []bind
	cgroup jobCgroup
	// ctx ends when EndJob begins, which ends the job's calls in flight.
	ctx    context.Context
	cancel context.CancelFunc
	// calls counts the job's calls in flight, under the job table's lock.
	// idle is made, under it, as the first EndJob begins, which ends the
	// job for every call, and closed once none is left in flight.
	calls int
	idle  chan struct{}
	// endLock is held by the EndJob ending the job, one at a time; ended
	// and cgroupGone are set under it, once EndJob has ended the job and
	// removed its cgroup.
	endLock    chan struct{}
	ended      bool
	cgroupGone bool
}

// bind is a bind mount in a job's mount namespace: source, a directory, over
// target, both where they land in the job's root.
type bind struct{ source, target string }

// isolation is the kernel's side of keeping jobs apart, so the job calls are
// tested without privilege.
type isolation interface {
	// newCgroup makes job id's cgroup, in the job's root at root.
	newCgroup(root, id string) (jobCgroup, error)
	// enter gives the calling thread, which is locked to its goroutine and
	// never unlocked, a mount namespace of its own, with each of binds
	// mounted in the job's root at root.
	enter(root string, binds []bind) error
}

// jobCgroup is a job's cgroup.
type jobCgroup interface {
	// fd is a descriptor of the cgroup's directory, which a process is
	// born in (clone3's CLONE_INTO_CGROUP); -1 for none.
	fd() int
	// kill kills every process in the cgroup with SIGKILL, at once, and
	// waits until it is empty, or ctx ends.
	kill(ctx context.Context) error
	// remove removes the cgroup, which must be empty, and closes its
	// descriptor, also when the removal fails; it may be called again after
	// a failure.
	remove() error
}

// jobTable is the jobs the agent has begun and not ended.
type jobTable struct {
	mu sync.Mutex
	// jobs are the jobs by id; nil while BeginJob makes the job. A job
	// stays until an EndJob of it succeeds.
	jobs map[string]*job
	// begins are the ids BeginJob is making a job for, each with a channel
	// closed once it has stored the job or dropped the id.
	begins map[string]chan struct{}
	// dirs is held while BeginJob makes a job's directories, and while
	// EndJob deletes a job's parents: two jobs' act paths, or temp
	// directories, can share a parent one of them created, which the
	// other must not find deleted under it.
	dirs sync.Mutex
}

// noSuchJob is the error of a call naming a job the agent doesn't know or
// has ended.
func noSuchJob(id string) error {
	return status.Errorf(codes.FailedPrecondition, "job %s: the agent has no such job, or it has ended", id)
}

// use returns job id and counts a call of it in, until done; id "" is no
// job, and a nil job. A job the agent doesn't know, or has ended or begun
// ending, is FailedPrecondition.
func (t *jobTable) use(id string) (j *job, done func(), err error) {
	if id == "" {
		return nil, func() {}, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	j = t.jobs[id]
	if j == nil || j.idle != nil {
		return nil, nil, noSuchJob(id)
	}
	j.calls++
	return j, func() { t.done(j) }, nil
}

// done counts a call of j out.
func (t *jobTable) done(j *job) {
	t.mu.Lock()
	defer t.mu.Unlock()
	j.calls--
	if j.calls == 0 && j.idle != nil {
		close(j.idle)
	}
}

// reserve claims id for a job BeginJob is making.
func (t *jobTable) reserve(id string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.jobs[id]; ok {
		return status.Errorf(codes.AlreadyExists, "job %s: the agent already has it", id)
	}
	if t.jobs == nil {
		t.jobs, t.begins = map[string]*job{}, map[string]chan struct{}{}
	}
	t.jobs[id] = nil
	t.begins[id] = make(chan struct{})
	return nil
}

// set puts j in id's reservation, or drops the reservation for a nil j,
// and lets the EndJobs waiting for it go on.
func (t *jobTable) set(id string, j *job) {
	t.mu.Lock()
	defer t.mu.Unlock()
	close(t.begins[id])
	delete(t.begins, id)
	if j == nil {
		delete(t.jobs, id)
		return
	}
	t.jobs[id] = j
}

// end returns job id, which from now on no call begins, ending: the job
// stays until forget, so an EndJob that fails can be retried. A job
// BeginJob is still making it waits for, until ctx ends: the plugin ends a
// job whose begin it gave up on, which must not be left running.
func (t *jobTable) end(ctx context.Context, id string) (*job, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	j := t.jobs[id]
	for j == nil {
		begun, ok := t.begins[id]
		if !ok {
			return nil, noSuchJob(id)
		}
		t.mu.Unlock()
		select {
		case <-begun:
		case <-ctx.Done():
			t.mu.Lock()
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		t.mu.Lock()
		j = t.jobs[id]
	}
	if j.idle == nil {
		j.idle = make(chan struct{})
		if j.calls == 0 {
			close(j.idle)
		}
	}
	return j, nil
}

// forget removes job j, which EndJob has ended, holding its endLock: the
// table grows only with the jobs running, or whose end failed.
func (t *jobTable) forget(j *job) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.jobs, j.id)
	j.ended = true
}

func (s *server) isolation() isolation {
	if s.iso == nil {
		return kernelIsolation{}
	}
	return s.iso
}

// BeginJob begins a job in the VM: it creates the job's act path and temp
// directory, the workspace parent and /tmp when the image lacks them, the
// job's private workspace and /tmp, and its cgroup.
func (s *server) BeginJob(_ context.Context, req *agentv1.BeginJobRequest) (*agentv1.BeginJobResponse, error) {
	if err := checkBeginJob(req); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "begin job %s: %v", req.GetJobId(), err)
	}
	id := req.GetJobId()
	if err := s.jobs.reserve(id); err != nil {
		return nil, err
	}
	j, err := s.makeJob(req)
	if err != nil {
		s.jobs.set(id, nil)
		return nil, status.Errorf(codes.FailedPrecondition, "begin job %s: %v", id, err)
	}
	s.jobs.set(id, j)
	s.log.Info("job begun", "job", id, "act_path", req.GetActPath(), "temp_dir", req.GetTempDir(), "workdir_parent", req.GetWorkdirParent())
	return &agentv1.BeginJobResponse{}, nil
}

// checkBeginJob refuses a malformed BeginJob: a job id that is no path
// component, a path that is not absolute and clean or is /, and two of the
// act path, temp directory, workspace parent, /tmp and the agent's own
// directory one at or under the other.
func checkBeginJob(req *agentv1.BeginJobRequest) error {
	if !jobIDPattern.MatchString(req.GetJobId()) {
		return fmt.Errorf("job id %q: want 1 to 64 of A-Z, a-z, 0-9, - and _", req.GetJobId())
	}
	named := []struct{ what, path string }{
		{"act path", req.GetActPath()},
		{"temp directory", req.GetTempDir()},
		{"workspace parent", req.GetWorkdirParent()},
	}
	for _, n := range named {
		if !path.IsAbs(n.path) || path.Clean(n.path) != n.path || n.path == "/" {
			return fmt.Errorf("%s %q: want an absolute, clean path other than /", n.what, n.path)
		}
	}
	named = append(named, struct{ what, path string }{"/tmp", tmpDir}, struct{ what, path string }{"the agent's directory", agentDir})
	for i, a := range named {
		for _, b := range named[i+1:] {
			if overlap(a.path, b.path) {
				return fmt.Errorf("%s %s and %s %s: one is at or under the other", a.what, a.path, b.what, b.path)
			}
		}
	}
	return nil
}

// makeJob makes the job req begins, and undoes what it made when it fails.
func (s *server) makeJob(req *agentv1.BeginJobRequest) (j *job, err error) {
	s.jobs.dirs.Lock()
	defer s.jobs.dirs.Unlock()
	// made is every directory created for the job's act path, temp
	// directory and private directory, parents first.
	var made, leaves []string
	record := func(place string) { made = append(made, place) }
	var cg jobCgroup
	defer func() {
		if err == nil {
			return
		}
		if cg != nil {
			_ = cg.remove()
		}
		_ = s.removeInRoot(leaves...)
		_ = s.removeEmpty(parentsOf(made, leaves))
	}()
	m := kernel{}
	// The shared workspace parent and /tmp are the private ones' mount
	// points, and give them their owner and mode.
	wsPlace, err := m.makeDir(s.root, req.GetWorkdirParent(), 0o755)
	if err != nil {
		return nil, fmt.Errorf("workspace parent: %w", err)
	}
	tmpPlace, err := m.makeDir(s.root, tmpDir, 0o1777)
	if err != nil {
		return nil, err
	}
	if wsPlace == "" {
		return nil, fmt.Errorf("workspace parent %s is not a directory in the image", req.GetWorkdirParent())
	}
	if tmpPlace == "" {
		return nil, fmt.Errorf("%s is not a directory in the image", tmpDir)
	}
	actPlace, err := s.makeFreshDir(req.GetActPath(), "act path", 0o777, record)
	if err != nil {
		return nil, err
	}
	leaves = append(leaves, actPlace)
	tempPlace, err := s.makeFreshDir(req.GetTempDir(), "temp directory", 0o1777, record)
	if err != nil {
		return nil, err
	}
	leaves = append(leaves, tempPlace)
	// An image's symlink, such as /var/run -> /tmp, can land two of them
	// one under the other though their paths are apart.
	landed := []struct{ what, place string }{
		{"act path " + req.GetActPath(), actPlace},
		{"temp directory " + req.GetTempDir(), tempPlace},
		{"workspace parent " + req.GetWorkdirParent(), wsPlace},
		{tmpDir, tmpPlace},
		{"the agent's directory " + agentDir, agentDir},
	}
	for i, a := range landed {
		for _, b := range landed[i+1:] {
			if overlap(a.place, b.place) {
				return nil, fmt.Errorf("%s lands at %s and %s at %s, one at or under the other", a.what, a.place, b.what, b.place)
			}
		}
	}
	if _, err := m.makeDir(s.root, jobsDir, 0o700); err != nil {
		return nil, err
	}
	private, err := s.makeFreshDir(jobsDir+"/"+req.GetJobId(), "private directory", 0o700, record)
	if err != nil {
		return nil, err
	}
	leaves = append(leaves, private)
	if err := s.makeDirLike(private+"/workspace", wsPlace); err != nil {
		return nil, err
	}
	if err := s.makeDirLike(private+"/tmp", tmpPlace); err != nil {
		return nil, err
	}
	cg, err = s.isolation().newCgroup(s.root, req.GetJobId())
	if err != nil {
		return nil, fmt.Errorf("cgroup: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &job{
		id:            req.GetJobId(),
		workdirParent: req.GetWorkdirParent(),
		leaves:        leaves,
		parents:       parentsOf(made, leaves),
		binds:         []bind{{private + "/workspace", wsPlace}, {private + "/tmp", tmpPlace}},
		cgroup:        cg,
		ctx:           ctx, cancel: cancel,
		endLock: make(chan struct{}, 1),
	}, nil
}

// parentsOf is made without leaves.
func parentsOf(made, leaves []string) []string {
	var parents []string
	for _, p := range made {
		if !slices.Contains(leaves, p) {
			parents = append(parents, p)
		}
	}
	return parents
}

// makeFreshDir creates the directory p in the job's root, with mode, which
// must not exist yet, and returns where it landed; made is told where each
// directory it creates, p and its missing parents, lands.
func (s *server) makeFreshDir(p, what string, mode uint32, made func(place string)) (string, error) {
	rootFd, err := syscall.Open(s.root, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = syscall.Close(rootFd) }()
	fd, err := openInRoot(rootFd, strings.TrimPrefix(p, "/"), 0)
	if err == nil {
		_ = syscall.Close(fd)
		return "", fmt.Errorf("%s %s exists", what, p)
	}
	if !errors.Is(err, syscall.ENOENT) {
		return "", fmt.Errorf("%s %s: %w", what, p, err)
	}
	place, err := makeDirIn(rootFd, p, mode, made)
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", what, p, err)
	}
	return place, nil
}

// makeDirLike creates the directory p, where nothing is, in the job's root,
// with the owner and mode of the directory like: the private one is what a
// step finds where the shared one is.
func (s *server) makeDirLike(p, like string) error {
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Stat(rel(like))
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat %s: no owner", like)
	}
	if err := root.Mkdir(rel(p), 0o700); err != nil {
		return err
	}
	// The owner first, since a chown clears the set-id bits; changed only
	// when it differs, so the tests run unprivileged.
	if int(st.Uid) != os.Getuid() || int(st.Gid) != os.Getgid() {
		if err := root.Lchown(rel(p), int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	return root.Chmod(rel(p), fi.Mode()&(fs.ModePerm|fs.ModeSticky|fs.ModeSetuid|fs.ModeSetgid))
}

// rel is the place p, an absolute path in the job's root, relative to it.
func rel(p string) string {
	if r := strings.TrimPrefix(p, "/"); r != "" {
		return r
	}
	return "."
}

// removeInRoot deletes each place, with everything under it, inside the
// job's root: a symlink a job left on the way never leads out of it.
func (s *server) removeInRoot(places ...string) error {
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var errs []error
	for _, p := range places {
		if err := root.RemoveAll(rel(p)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeEmpty deletes each of places, directories created parents first,
// inside the job's root, deepest first, while it is empty: one that holds
// something, such as another job's act path, or is gone, stays as it is.
func (s *server) removeEmpty(places []string) error {
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var errs []error
	for _, p := range slices.Backward(places) {
		err := root.Remove(rel(p))
		if err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// EndJob ends a job: from its start no call of the job begins, and the ones
// in flight end; it kills the job's cgroup at once and waits until it is
// empty and the calls have ended, deletes the job's directories and
// cgroup, then writes the VM's read-write storage through to the host with
// a sync, freezing nothing: the VM's other jobs keep using it. One that
// fails leaves the job ending, and a later EndJob of it tries again.
func (s *server) EndJob(ctx context.Context, req *agentv1.EndJobRequest) (*agentv1.EndJobResponse, error) {
	j, err := s.jobs.end(ctx, req.GetJobId())
	if err != nil {
		return nil, err
	}
	select {
	case j.endLock <- struct{}{}:
	case <-ctx.Done():
		return nil, s.endFailed(ctx, j, "wait for the EndJob ending it", ctx.Err())
	}
	defer func() { <-j.endLock }()
	if j.ended {
		return nil, noSuchJob(j.id)
	}
	if err := s.endJob(ctx, j); err != nil {
		return nil, err
	}
	s.jobs.forget(j)
	s.log.Info("job ended", "job", j.id)
	return &agentv1.EndJobResponse{}, nil
}

// endJob is EndJob of job j, holding its endLock. Each step is one a
// retry can take again: a cgroup removed is not killed again.
func (s *server) endJob(ctx context.Context, j *job) error {
	j.cancel()
	if !j.cgroupGone {
		if err := j.cgroup.kill(ctx); err != nil {
			return s.endFailed(ctx, j, "kill its cgroup", err)
		}
	}
	select {
	case <-j.idle:
	case <-ctx.Done():
		return s.endFailed(ctx, j, "wait for its calls in flight", ctx.Err())
	}
	var errs []error
	if !j.cgroupGone {
		// A call that was starting a process as the cgroup was killed may
		// have started it since: no call of the job runs any more, so this
		// kill leaves the cgroup empty for good.
		if err := j.cgroup.kill(ctx); err != nil {
			return s.endFailed(ctx, j, "kill its cgroup", err)
		}
		if err := j.cgroup.remove(); err != nil {
			errs = append(errs, fmt.Errorf("remove its cgroup: %w", err))
		} else {
			j.cgroupGone = true
		}
	}
	if err := s.removeJobDirs(j); err != nil {
		errs = append(errs, fmt.Errorf("delete its directories: %w", err))
	}
	if err := s.syncUntil(ctx); err != nil {
		return s.endFailed(ctx, j, "sync", err)
	}
	if err := errors.Join(errs...); err != nil {
		return s.endFailed(ctx, j, "clean up", err)
	}
	return nil
}

// removeJobDirs deletes job j's directories, then the parents BeginJob
// created for them while they are empty.
func (s *server) removeJobDirs(j *job) error {
	err := s.removeInRoot(j.leaves...)
	s.jobs.dirs.Lock()
	defer s.jobs.dirs.Unlock()
	return errors.Join(err, s.removeEmpty(j.parents))
}

// syncUntil writes the VM's read-write storage through to the host, as
// Flush does, waiting until ctx ends: a sync that hangs, on a host that
// doesn't answer, keeps only its own goroutine, which ends with it.
func (s *server) syncUntil(ctx context.Context) error {
	f := s.flusher
	if f == nil {
		f = kernelFlusher{}
	}
	synced := make(chan struct{})
	go func() {
		f.sync()
		close(synced)
	}()
	select {
	case <-synced:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// endFailed is EndJob's error when it can't end job j: the job stays
// ending, with what is left of its directories and cgroup, until an EndJob
// of it succeeds.
func (s *server) endFailed(ctx context.Context, j *job, what string, err error) error {
	s.log.Warn("job not ended", "job", j.id, "step", what, "err", err)
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	return status.Errorf(codes.FailedPrecondition, "end job %s: %s: %v", j.id, what, err)
}

// inJob runs fn in job j's mounts: on a thread of its own, in a fresh mount
// namespace with the job's private workspace and /tmp mounted, which a
// process fn starts inherits. The thread never runs anything else, and
// ends with fn, its namespace with it. A nil j is no job: fn runs as it is.
// A namespace that can't be made is a *jobMountsError.
func (s *server) inJob(j *job, fn func() error) error {
	if j == nil {
		return fn()
	}
	done := make(chan error, 1)
	go func() {
		// Never unlocked: the thread ends with the goroutine, so no other
		// goroutine runs in the job's namespace.
		runtime.LockOSThread()
		if err := s.isolation().enter(s.root, j.binds); err != nil {
			done <- &jobMountsError{job: j.id, err: err}
			return
		}
		done <- fn()
	}()
	return <-done
}

// jobMountsError is a job's mount namespace that can't be made.
type jobMountsError struct {
	job string
	err error
}

func (e *jobMountsError) Error() string { return fmt.Sprintf("job %s: its mounts: %v", e.job, e.err) }
func (e *jobMountsError) Unwrap() error { return e.err }

// checkWorkspace refuses an Exec of job j whose GITHUB_WORKSPACE, if env
// sets one, is not at or under the job's workspace parent: only there is
// it the job's own.
func (j *job) checkWorkspace(env secret.Env) error {
	ws, ok := env["GITHUB_WORKSPACE"]
	if !ok {
		return nil
	}
	p := ws.Reveal()
	if c := path.Clean(p); path.IsAbs(p) && (c == j.workdirParent || strings.HasPrefix(c, j.workdirParent+"/")) {
		return nil
	}
	return fmt.Errorf("GITHUB_WORKSPACE %s is not under the job's workspace parent %s", p, j.workdirParent)
}

// overlap reports whether one of a and b, absolute, clean paths, is at or
// under the other.
func overlap(a, b string) bool {
	return a == b || a == "/" || b == "/" || nested(a, b) != ""
}

// kernelIsolation is the real isolation.
type kernelIsolation struct{}

// cgroupParent is where the agent makes each job's cgroup, in the job's
// root: one directory of its own under the cgroup2 root.
const cgroupParent = "/sys/fs/cgroup/runner-microvm"

func (kernelIsolation) newCgroup(root, id string) (jobCgroup, error) {
	parent := path.Join(root, cgroupParent)
	if err := syscall.Mkdir(parent, 0o755); err != nil && !errors.Is(err, syscall.EEXIST) {
		return nil, fmt.Errorf("make %s: %w", parent, err)
	}
	dir := parent + "/" + id
	if err := syscall.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("make %s: %w", dir, err)
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = syscall.Rmdir(dir)
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}
	return &kernelCgroup{dir: dir, dirFd: fd}, nil
}

// enter unshares the thread's mount namespace, makes every mount in it
// private, so nothing it mounts reaches the VM's own, and binds each source
// over its target, each looked up inside the job's root.
func (kernelIsolation) enter(root string, binds []bind) error {
	if err := syscall.Unshare(syscall.CLONE_NEWNS); err != nil {
		return fmt.Errorf("unshare: %w", err)
	}
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make / private: %w", err)
	}
	rootFd, err := syscall.Open(root, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(rootFd) }()
	for _, b := range binds {
		target, err := openInRoot(rootFd, rel(b.target), 0)
		if err != nil {
			return fmt.Errorf("%s: %w", b.target, err)
		}
		err = bindOnto(path.Join(root, b.source), target)
		_ = syscall.Close(target)
		if err != nil {
			return fmt.Errorf("bind %s over %s: %w", b.source, b.target, err)
		}
	}
	return nil
}

// kernelCgroup is a job's cgroup in the cgroup2 hierarchy.
type kernelCgroup struct {
	dir   string
	dirFd int
}

func (c *kernelCgroup) fd() int { return c.dirFd }

// kill writes cgroup.kill, which sends SIGKILL to every process in the
// cgroup, those that left their process group included, then reads
// cgroup.events until it says the cgroup is empty.
func (c *kernelCgroup) kill(ctx context.Context) error {
	if err := os.WriteFile(c.dir+"/cgroup.kill", []byte("1"), 0); err != nil {
		return err
	}
	return waitEmpty(ctx, func() (bool, error) {
		b, err := os.ReadFile(c.dir + "/cgroup.events")
		if err != nil {
			return false, err
		}
		for line := range strings.Lines(string(b)) {
			if strings.TrimSpace(line) == "populated 0" {
				return true, nil
			}
		}
		return false, nil
	})
}

// waitEmpty asks empty until it says so, at first every millisecond, then
// less often, at most every 50 ms, until ctx ends: a kill's processes are
// gone within milliseconds, unless one is stuck in the kernel.
func waitEmpty(ctx context.Context, empty func() (bool, error)) error {
	pause := time.Millisecond
	for {
		ok, err := empty()
		if err != nil || ok {
			return err
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		pause = min(2*pause, 50*time.Millisecond)
	}
}

func (c *kernelCgroup) remove() error {
	err := syscall.Rmdir(c.dir)
	if c.dirFd >= 0 {
		_ = syscall.Close(c.dirFd)
		c.dirFd = -1
	}
	if err != nil && !errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("remove %s: %w", c.dir, err)
	}
	return nil
}
