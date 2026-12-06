// SPDX-License-Identifier: GPL-3.0-or-later

package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/agentclient"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/config"
	pluginv1alpha "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/plugin/v1alpha"
	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/imagecache"
)

// sharedVM is a shared profile's one VM (ADR 0006). The plugin owns it as
// an internal job of one VM outside the job table: its own environment id,
// job process, job network, disk locks, logs and context, never a job's. Its
// boot and stop run in its owner goroutine (runShared), so cancelling the
// Start of the job whose arrival booted it cancels nothing of it. Its jobs
// attach to it at Start and detach at Remove; it stops, flushed, once the
// last has detached, or at once when it dies.
type sharedVM struct {
	// job is the VM as a job of one VM, the job's container, booted from
	// the image of the label of the job that started it, with that job's
	// copy of the profile (CFG-7). Its id names its directories, as a job's
	// does. Only the owner goroutine changes it; what it sets before
	// booted closes (its agent, gone) is read by the VM's jobs after.
	job *job
	// booted closes once its boot has ended, and bootErr and img say how:
	// its error, or the image it booted from.
	booted  chan struct{}
	bootErr error
	img     imagecache.Image
	// agent is its agent, once booted: job's agent, which its teardown
	// clears, kept here for its jobs.
	agent *agentclient.Client
	// stop closes once its last job has detached, and stopped once it is
	// torn down: its job process reaped, its admission released and its
	// files deleted or its logs kept.
	stop     chan struct{}
	stopOnce sync.Once
	stopped  chan struct{}

	// users and stopping are guarded by the server's mu. users counts the
	// jobs whose Start has attached to the VM, or waits for its boot, and
	// which have not detached; stopping is set once the VM takes no more
	// jobs: its last job detached, or it died or failed to boot.
	users    int
	stopping bool

	// lines are its boot's progress lines, which every job waiting on the
	// boot sees, each at its own Start's time; changed closes, and is made
	// anew, at each line. mu guards both.
	mu      sync.Mutex
	lines   []string
	changed chan struct{}
}

// publish adds text to the progress lines of vm's boot.
func (vm *sharedVM) publish(text string) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	vm.lines = append(vm.lines, text)
	close(vm.changed)
	vm.changed = make(chan struct{})
}

// follow sends p every progress line of vm's boot, those published already
// included, until the boot has ended, and returns its error. It returns
// ctx's error as soon as ctx ends.
func (vm *sharedVM) follow(ctx context.Context, p *progress) error {
	next := 0
	send := func() <-chan struct{} {
		vm.mu.Lock()
		lines, changed := vm.lines[next:], vm.changed
		vm.mu.Unlock()
		for _, l := range lines {
			p.line("%s", l)
		}
		next += len(lines)
		return changed
	}
	for {
		changed := send()
		select {
		case <-vm.booted:
			send()
			return vm.bootErr
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// dead reports whether vm can take no job: its boot failed, or its VM has
// died since. It is false while vm boots.
func (vm *sharedVM) dead() bool {
	select {
	case <-vm.booted:
		return vm.bootErr != nil || vm.job.gone.Err() != nil
	default:
		return false
	}
}

// sharedActPath and sharedTempDir are the act path and the temp directory of
// the job id on a shared profile, which Create returns: under a directory of
// the job's own in the guest, outside /tmp, the workspace parent and the
// agent's directory, so no other job's can be at or under them, and named by
// the environment id, which the plugin chooses.
func sharedActPath(id string) string { return path.Join(config.SharedJobsDir, id, "act") }

func sharedTempDir(id string) string { return path.Join(config.SharedJobsDir, id, "tmp") }

// sharedRefusal fails the Create of a job on the shared profile name, whose
// label argument is arg, image the label's image and req the runner's
// image, a workflow's own container: image when not the label's, with
// services the workflow's, when the job can't run in the shared VM:
// FailedPrecondition, naming the label. A job with its own container: image
// would need a VM of its own, and a service's VM would sit on a job network
// the shared VM isn't on.
func sharedRefusal(arg, name, image, req string, services int) error {
	if req != "" && req != image {
		return status.Errorf(codes.FailedPrecondition,
			"label %q: the job's own container: image, %s, can't run on the shared profile %s, whose jobs all run in its shared VM, booted from the label's image", arg, req, name)
	}
	if services > 0 {
		return status.Errorf(codes.FailedPrecondition,
			"label %q: a job with services can't run on the shared profile %s: a service's VM couldn't reach the shared VM's network", arg, name)
	}
	return nil
}

// sharedConflict fails, naming both, when the shared VM of the profile name
// runs, and another image than image or another copy of the profile than
// prof: a running VM keeps the image and the profile copy it booted with
// until it stops (CFG-7). arg is the job's label argument. s.mu is held.
func (s *Server) sharedConflict(arg, name, image string, prof config.Profile) error {
	vm := s.shared[name]
	if vm == nil || vm.stopping || vm.dead() {
		return nil
	}
	if vm.job.image != image {
		return status.Errorf(codes.FailedPrecondition,
			"label %q: shared VM %s is running image %s, and this job's label gives image %s", arg, name, vm.job.image, image)
	}
	if reflect.DeepEqual(vm.job.profile, prof) {
		return nil
	}
	// The side whose copy is the config's current profile is the reloaded
	// one: a job created before a reload can meet a VM booted after it.
	current, _ := s.profiles.Lookup(name)
	switch {
	case reflect.DeepEqual(prof, current):
		return status.Errorf(codes.FailedPrecondition,
			"label %q: shared VM %s is running with profile %s as it was before the config was reloaded, and this job has the reloaded profile", arg, name, name)
	case reflect.DeepEqual(vm.job.profile, current):
		return status.Errorf(codes.FailedPrecondition,
			"label %q: shared VM %s is running with profile %s as reloaded after this job was created, and this job has the profile as it was before the reload", arg, name, name)
	default:
		return status.Errorf(codes.FailedPrecondition,
			"label %q: shared VM %s is running with profile %s as one load of the config had it, and this job has it as another, neither the current one", arg, name, name)
	}
}

// attach makes j, a job on a shared profile, a user of its profile's shared
// VM, and returns it, booting a VM when none runs (booter). It fails when the
// running VM has another image or profile copy than j (sharedConflict), and
// during the plugin's stop.
func (s *Server) attach(j *job) (vm *sharedVM, booter bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false, errShuttingDown
	}
	if err := s.sharedConflict(j.label, j.profileName, j.image, j.profile); err != nil {
		// Its status is Create's; Start sends the message alone, with
		// FailedPrecondition (startError).
		return nil, false, errors.New(status.Convert(err).Message())
	}
	if vm := s.shared[j.profileName]; vm != nil && !vm.stopping && !vm.dead() {
		vm.users++
		return vm, false, nil
	}
	id, err := s.newSharedID()
	if err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	vm = &sharedVM{
		job: &job{
			id: id, image: j.image, created: time.Now(), hostname: j.hostname,
			profileName: j.profileName, profile: j.profile, ctx: ctx, cancel: cancel, mu: newJobLock(),
		},
		booted: make(chan struct{}), stop: make(chan struct{}), stopped: make(chan struct{}),
		changed: make(chan struct{}), users: 1,
	}
	s.shared[j.profileName] = vm
	s.sharedVMs.Add(1)
	go s.runShared(vm, j.id)
	return vm, true, nil
}

// newSharedID returns a fresh environment id for a shared VM: a prefix of
// its own, so it is never a job's, and fresh as a job's is, among the shared
// VMs and kept logs. s.mu is held.
func (s *Server) newSharedID() (string, error) {
	for {
		id, err := s.newID()
		if err != nil {
			return "", fmt.Errorf("new environment id: %w", err)
		}
		id = "shared-" + strings.TrimPrefix(id, "job-")
		if s.sharedID(id) || s.hasKeptLogs(id) {
			continue
		}
		return id, nil
	}
}

// sharedID reports whether a shared VM has the id. s.mu is held.
func (s *Server) sharedID(id string) bool {
	for _, vm := range s.shared {
		if vm.job.id == id {
			return true
		}
	}
	return false
}

// runShared is vm's owner: it boots vm, sending its progress lines to the
// jobs waiting on it, then waits until its last job has detached, or it
// has died, and tears it down as Remove tears down a job: flushed, unless it
// died, its job process reaped, its admission released, its logs kept or
// deleted. by names the job whose arrival booted it.
func (s *Server) runShared(vm *sharedVM, by string) {
	defer s.sharedVMs.Done()
	defer close(vm.stopped)
	j := vm.job
	log := s.log.With("env", j.id)
	log.Info("booting a shared VM", "profile", j.profileName, "image", j.image, "hostname", j.hostname, "for", by)
	p := &progress{ctx: j.ctx, begin: time.Now(), log: log, sink: vm.publish}
	img, err := s.bootShared(j, p)
	if err != nil {
		// Torn down before the jobs waiting on it see the failure, as a
		// failed Start's job is before Start returns: the next job never
		// meets its disks still held.
		log.Error("the shared VM failed to boot", "err", withoutOutput(err))
		s.retire(vm)
		_ = s.remove(context.Background(), j)
		vm.bootErr = err
		close(vm.booted)
		return
	}
	vm.img, vm.agent = img, j.agent
	close(vm.booted)
	log.Info("the shared VM is ready", "took", time.Since(p.begin).Round(time.Millisecond), "image", j.image, "digest", img.Digest,
		"layers", len(img.Layers), "layers_pulled", img.Pulled, "profile", j.profileName)
	select {
	case <-vm.stop:
	case <-j.gone.Done():
		log.Error("the shared VM died; every job in it fails at its next call", "err", context.Cause(j.gone))
	}
	s.retire(vm)
	_ = s.remove(context.Background(), j)
}

// bootShared boots j, a shared VM, under its own context, as Start boots a
// job, and starts watching its job process.
func (s *Server) bootShared(j *job, p *progress) (imagecache.Image, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.started = true
	img, err := s.boot(j.ctx, j, p)
	if err != nil {
		return imagecache.Image{}, err
	}
	gone, markGone := context.WithCancelCause(context.Background())
	j.gone, j.watched = gone, make(chan struct{})
	go s.watch(j, j.proc, markGone, j.watched)
	j.ready.Store(true)
	return img, nil
}

// retire takes vm out of the shared VMs, so the next job boots a fresh one.
func (s *Server) retire(vm *sharedVM) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vm.stopping = true
	if s.shared[vm.job.profileName] == vm {
		delete(s.shared, vm.job.profileName)
	}
}

// detach ends j's use of its shared VM. When j was its last user, the VM
// takes no more jobs, its boot is cancelled if it still boots, and its owner
// stops it: detach then returns a channel that closes once it has stopped.
// j.mu is held.
func (s *Server) detach(j *job) <-chan struct{} {
	vm := j.vm
	if vm == nil {
		return nil
	}
	j.vm, j.agent = nil, nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if vm.users--; vm.users > 0 {
		return nil
	}
	vm.stopping = true
	if s.shared[vm.job.profileName] == vm {
		delete(s.shared, vm.job.profileName)
	}
	vm.stopOnce.Do(func() {
		close(vm.stop)
		vm.job.cancel()
	})
	return vm.stopped
}

// startShared does Start's work on j, a job on a shared profile, which is
// locked: it attaches j to its profile's shared VM, booting one when none
// runs, sends the boot's progress lines while j waits for it, and begins j
// in the VM once it is ready. It returns the VM's image. On error, the
// caller leaves the VM (leaveShared).
func (s *Server) startShared(ctx context.Context, j *job, p *progress) (imagecache.Image, error) {
	vm, booter, err := s.attach(j) //nolint:contextcheck // the shared VM boots under its own context, never a job's (ADR 0006)
	if err != nil {
		return imagecache.Image{}, err
	}
	j.vm = vm
	name, id := j.profileName, vm.job.id
	select {
	case <-vm.booted:
		// Its boot's progress is the jobs' that waited on it: this job
		// sees only its own lines.
		s.mu.Lock()
		others := vm.users - 1
		s.mu.Unlock()
		p.line("attaching to running shared VM %s (%s); %d other jobs in it", name, id, others)
		err = vm.bootErr
	default:
		if booter {
			p.line("booting shared VM %s (%s)", name, id)
		} else {
			p.line("waiting for shared VM %s (%s), which another job is booting", name, id)
		}
		err = vm.follow(ctx, p)
	}
	if err != nil {
		if ctx.Err() != nil {
			return imagecache.Image{}, ctx.Err()
		}
		return imagecache.Image{}, fmt.Errorf("shared VM %s (%s): %w", name, id, err)
	}
	if vm.job.gone.Err() != nil {
		return imagecache.Image{}, vmGone(vm)
	}
	// Begun from the moment BeginJob is sent: a call cut short by ctx may
	// have begun the job all the same, so a failed Start ends it in the VM.
	j.begun, j.agent = true, vm.agent
	err = j.agent.BeginJob(ctx, &agentv1.BeginJobRequest{
		JobId: j.id, ActPath: j.actPath, TempDir: j.tempDir, WorkdirParent: j.profile.WorkdirParent,
	})
	if err != nil {
		if vm.job.gone.Err() != nil {
			return imagecache.Image{}, vmGone(vm)
		}
		if ctx.Err() != nil {
			return imagecache.Image{}, ctx.Err()
		}
		// The agent answered: it did not begin the job.
		j.begun = false
		return imagecache.Image{}, fmt.Errorf("shared VM %s (%s): the agent did not begin the job: %s", name, id, status.Convert(err).Message())
	}
	j.gone = vm.job.gone
	if booter {
		p.line("attached to shared VM %s, booted by this job", name)
	} else {
		p.line("attached to shared VM %s, booted by another job", name)
	}
	s.writeSharedJobLog(j, vm)
	return vm.img, nil
}

// vmGone is the error of a Start whose shared VM died before the job began
// in it: the status every call in the VM fails with, its message the VM's
// exit and last output.
func vmGone(vm *sharedVM) error {
	return errors.New(status.Convert(context.Cause(vm.job.gone)).Message())
}

// writeSharedJobLog writes j's job process log: j has no job process, so
// the log names the shared VM it runs in and where that VM's logs are,
// which span every job that used it. A log that can't be written costs the
// job nothing.
func (s *Server) writeSharedJobLog(j *job, vm *sharedVM) {
	dir := s.jobStateDir(j.id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.log.Warn("could not write the job's log", "env", j.id, "err", err)
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, jobLogName), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // G304: a log of the plugin's own
	if err != nil {
		s.log.Warn("could not write the job's log", "env", j.id, "err", err)
		return
	}
	attrs := []any{"env", j.id, "shared_vm", vm.job.id, "profile", j.profileName, "vm_logs", s.jobStateDir(vm.job.id)}
	if s.cfg.KeepJobLogs {
		attrs = append(attrs, "kept_logs", filepath.Join(s.cfg.Dirs.State, "logs", vm.job.id))
	}
	slog.New(slog.NewTextHandler(f, nil)).Info("the job runs in a shared VM, whose logs span every job in it", attrs...)
	if err := f.Close(); err != nil {
		s.log.Warn("could not write the job's log", "env", j.id, "err", err)
	}
}

// completeShared ends a Start of j, attached to its shared VM, as complete
// ends a job's: the last progress line, then StartComplete with env.
func completeShared(ctx context.Context, p *progress, env map[string]string) error {
	p.line("started in %s", seconds(time.Since(p.begin)))
	if p.stalled {
		return ctx.Err()
	}
	return awaitDelivery(ctx, p.stream.Context(), func() error {
		return p.stream.Send(&pluginv1alpha.StartOutput{Output: &pluginv1alpha.StartOutput_StartComplete{
			StartComplete: &pluginv1alpha.StartComplete{ImageEnv: env},
		}})
	})
}

// leaveShared ends j, a job on a shared profile whose Start failed, in its
// VM, when it began there, and detaches it, without waiting for the VM's
// stop: Close waits for that.
func (s *Server) leaveShared(ctx context.Context, j *job) {
	s.endJob(ctx, j)
	s.detach(j)
}

// endJob ends j in its shared VM (EndJob), when it began there and the VM
// hasn't died: its processes are killed, its directories deleted, and its
// writes to the VM's read-write storage written through to the host
// (STO-9). It has the flush's timeout, and ends at once when the VM dies. A
// failure is logged, naming the job, and the caller carries on: the job is
// ending either way, and the VM's stop, at the latest, ends its processes
// and flushes its writes.
func (s *Server) endJob(ctx context.Context, j *job) {
	if !j.begun || j.vm == nil || j.vm.job.gone.Err() != nil {
		return
	}
	j.begun = false
	vm := j.vm
	ctx, cancel := context.WithTimeout(ctx, s.cfg.FlushTimeout)
	defer cancel()
	stop := context.AfterFunc(vm.job.gone, cancel) //nolint:contextcheck // gone only cancels the call's own context, derived from ctx
	defer stop()
	begin := time.Now()
	if err := j.agent.EndJob(ctx, j.id); err != nil {
		s.log.Warn("the job's end in its shared VM failed: its processes may run on, and its last writes may not be on the host, until the VM stops",
			"env", j.id, "shared_vm", vm.job.id, "err", err)
		return
	}
	s.log.Info("ended the job in its shared VM", "env", j.id, "shared_vm", vm.job.id, "took", time.Since(begin).Round(time.Millisecond))
}
