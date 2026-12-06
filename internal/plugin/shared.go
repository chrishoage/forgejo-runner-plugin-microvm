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
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/admission"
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

	// users, stopping, admitted and into are guarded by the server's mu.
	// users counts the jobs whose Start has attached to the VM, or waits
	// for its boot, and which have not detached; stopping is set once the
	// VM takes no more jobs: its last job detached, it died or failed to
	// boot, or its jobs moved; admitted while its admission is held, from
	// its boot's admission until its stop releases it, so while it holds
	// its profile's turn. A VM stopping and not admitted is out of its
	// profile's line (lineOf): it will never hold the turn, or no longer
	// does. into is the VM its jobs moved to, when they did before its
	// admission (regroup); moved closes then.
	users    int
	stopping bool
	admitted bool
	into     *sharedVM
	moved    chan struct{}

	// entered closes once its admission has reached its profile's turn:
	// it holds it or waits in its line. The VM after it in the line enters
	// its own queues only then, so the line's order is the turn's
	// (enterInOrder).
	entered   chan struct{}
	enterOnce sync.Once

	// lines are its boot's progress lines, which every job waiting on the
	// boot sees, each at its own Start's time, and the moment of its
	// admission among them; changed closes, and is made anew, at each
	// line. mu guards both.
	mu      sync.Mutex
	lines   []bootLine
	changed chan struct{}
}

// bootLine is a progress line of a shared VM's boot, or, with admitted set,
// the moment its boot was admitted.
type bootLine struct {
	text     string
	admitted bool
}

// publish adds text to the progress lines of vm's boot.
func (vm *sharedVM) publish(text string) { vm.add(bootLine{text: text}) }

func (vm *sharedVM) add(l bootLine) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	vm.lines = append(vm.lines, l)
	close(vm.changed)
	vm.changed = make(chan struct{})
}

// enter records that vm's admission has reached its profile's turn.
func (vm *sharedVM) enter() { vm.enterOnce.Do(func() { close(vm.entered) }) }

// errMoved is follow's error once the VM's jobs have moved to another.
var errMoved = errors.New("the shared VM's jobs moved to the one before it")

// follow sends p every progress line of vm's boot, those published already
// included, until the boot has ended, and returns its error; admitted, when
// not nil, runs in their place at the moment of the boot's admission. It
// returns errMoved once vm's jobs have moved to another VM, also when its
// boot has ended since, and ctx's error as soon as ctx ends.
func (vm *sharedVM) follow(ctx context.Context, p *progress, admitted func()) error {
	next := 0
	send := func() <-chan struct{} {
		vm.mu.Lock()
		lines, changed := vm.lines[next:], vm.changed
		vm.mu.Unlock()
		for _, l := range lines {
			switch {
			case !l.admitted:
				p.line("%s", l.text)
			case admitted != nil:
				admitted()
			}
		}
		next += len(lines)
		return changed
	}
	for {
		changed := send()
		select {
		case <-vm.moved:
			return errMoved
		case <-vm.booted:
			// Its jobs move before its boot is cancelled.
			if isClosed(vm.moved) {
				return errMoved
			}
			send()
			return vm.bootErr
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// isClosed reports whether ch is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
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

// attach makes j, a job on a shared profile, a user of a shared VM of its
// profile, and returns it. That is the last VM of the profile's line, when
// it takes j (takes) and no job waits behind it for a disk, the profile's
// turn or the memory it holds: joining it then overtakes nobody, and
// keeps nobody waiting for its memory longer. Otherwise attach makes
// a VM at the end of the line, which enters its queues once the VM before
// it has (enterInOrder), so it boots after those before it have stopped
// (booter), and j waits its turn in it. why says why j waits for the VM
// before its own, if it does (sharedWait), and mismatch whether that is
// another image or another copy of the profile. It fails during the
// plugin's stop.
func (s *Server) attach(j *job) (vm *sharedVM, booter bool, why string, mismatch bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false, "", false, errShuttingDown
	}
	line := s.lineOf(j.profileName)
	if n := len(line); n > 0 {
		if last := line[n-1]; last.takes(j.image, j.profile) {
			if _, behind := s.behind(last, nil); !behind {
				vm = last
			}
		}
	}
	if vm != nil {
		vm.users++
	} else {
		id, err := s.newSharedID()
		if err != nil {
			return nil, false, "", false, err
		}
		ctx, cancel := context.WithCancel(context.Background())
		vm = &sharedVM{
			job: &job{
				id: id, image: j.image, created: time.Now(), hostname: j.hostname,
				profileName: j.profileName, profile: j.profile, ctx: ctx, cancel: cancel, mu: newJobLock(),
			},
			booted: make(chan struct{}), stop: make(chan struct{}), stopped: make(chan struct{}),
			changed: make(chan struct{}), moved: make(chan struct{}), entered: make(chan struct{}), users: 1,
		}
		vm.job.owner = vm
		s.shared[j.profileName] = append(s.shared[j.profileName], vm)
		line = append(line, vm)
		s.sharedVMs.Add(1)
		go s.runShared(vm, j.id)
		booter = true
	}
	why, mismatch = s.sharedWait(line, vm, j.image, j.profile)
	return vm, booter, why, mismatch, nil
}

// takes reports whether vm takes a job with image and prof: it is not
// stopping or dead, and boots or runs that image with that copy of the
// profile. s.mu is held.
func (vm *sharedVM) takes(image string, prof config.Profile) bool {
	return !vm.stopping && !vm.dead() && vm.job.image == image && reflect.DeepEqual(vm.job.profile, prof)
}

// lineOf returns the profile name's line: its shared VMs, in the order
// they were made, less those stopping and not admitted, which will never
// hold its turn, or no longer do. s.mu is held.
func (s *Server) lineOf(name string) []*sharedVM {
	var line []*sharedVM
	for _, vm := range s.shared[name] {
		if !vm.stopping || vm.admitted {
			line = append(line, vm)
		}
	}
	return line
}

// behind reports whether a job waits behind vm in a disk queue or its
// profile's turn, or for memory while vm holds its own, and, when until is
// not nil, ahead of it, as admission's Behind says, naming the line. A VM
// out of its line that is still leaving those queues doesn't count. s.mu
// is held.
func (s *Server) behind(vm, until *sharedVM) (admission.Line, bool) {
	untilID := ""
	if until != nil {
		untilID = until.job.id
	}
	return s.admission.BehindUntil(vm.job.id, untilID, func(id string) bool {
		o := s.sharedByID(id)
		return o != nil && o.stopping && !o.admitted
	})
}

// regroup moves the jobs of each VM of the profile name's line that
// waits for no reason any more to the VM before it: one that is not
// admitted, whose predecessor takes its image and profile copy, with no
// job waiting behind that predecessor ahead of it. The reason it was made,
// a job waiting behind its predecessor, or a VM between them with another
// image or profile copy, has gone: its wait ended, or that VM left. Its
// jobs attach to the predecessor, its boot is cancelled, which gives back
// its places in its queues, and it leaves the line. s.mu is held.
func (s *Server) regroup(name string) {
	for {
		line := s.lineOf(name)
		i := 1
		for ; i < len(line); i++ {
			prev, vm := line[i-1], line[i]
			if vm.admitted || !prev.takes(vm.job.image, vm.job.profile) {
				continue
			}
			if _, ok := s.behind(prev, vm); !ok {
				break
			}
		}
		if i >= len(line) {
			return
		}
		prev, vm := line[i-1], line[i]
		s.log.Info("the shared VM waits for nothing any more: its jobs attach to the VM before it",
			"env", vm.job.id, "profile", name, "shared_vm", prev.job.id, "jobs", vm.users)
		vm.into = prev
		prev.users += vm.users
		vm.users = 0
		vm.stopping = true
		close(vm.moved)
		vm.stopOnce.Do(func() {
			close(vm.stop)
			vm.job.cancel()
		})
	}
}

// regroupAll regroups every profile's line. s.mu is not held.
func (s *Server) regroupAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, chain := range s.shared {
		if len(chain) > 1 {
			s.regroup(name)
		}
	}
}

// movedTo returns the VM vm's jobs are users of: vm, or the VM they moved
// to, and on. s.mu is held.
func movedTo(vm *sharedVM) *sharedVM {
	for vm.into != nil {
		vm = vm.into
	}
	return vm
}

// enterInOrder waits until the VM before vm in its profile's line has
// entered its queues as far as the turn (enter), or never will: its boot
// ended or its jobs moved. vm then enters its own, behind it, so the
// line's order is the turn's whichever VM's image is ready first. It
// returns ctx's cause if ctx ends first.
func (s *Server) enterInOrder(ctx context.Context, vm *sharedVM) error {
	for {
		prev := s.ahead(vm)
		if prev == nil {
			return nil
		}
		select {
		case <-prev.entered:
			return nil
		case <-prev.booted:
		case <-prev.moved:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// ahead returns the VM vm waits for to enter its queues: the nearest
// before it in its profile's VMs that has not entered them and still
// might, or nil when none, or when the nearest that has entered comes
// first.
func (s *Server) ahead(vm *sharedVM) *sharedVM {
	s.mu.Lock()
	defer s.mu.Unlock()
	chain := s.shared[vm.job.profileName]
	for i := slices.Index(chain, vm) - 1; i >= 0; i-- {
		prev := chain[i]
		switch {
		case isClosed(prev.entered):
			return nil
		case !isClosed(prev.booted) && !isClosed(prev.moved):
			return prev
		}
	}
	return nil
}

// sharedWait says why a job with image and prof, joining vm, the last of
// its profile's line, waits for the VM before it, the one that holds the
// profile's turn, or else the first: that VM stops; it runs another image
// or another copy of the profile than the job's (mismatch); a VM between
// them does, waiting for it to stop (mismatch too); or a job waits behind
// it for one of its disks or the turn, or for the memory it holds. It says nothing when vm is that VM.
// A running VM keeps the image and the profile copy it booted with until
// it stops (CFG-7), so a job that needs another waits for it to stop, and
// the jobs arriving after it wait behind it. s.mu is held.
func (s *Server) sharedWait(line []*sharedVM, vm *sharedVM, image string, prof config.Profile) (why string, mismatch bool) {
	at := 0
	if i := slices.IndexFunc(line, func(v *sharedVM) bool { return v.admitted }); i >= 0 {
		at = i
	}
	first := line[at]
	if first == vm {
		return "", false
	}
	if first.stopping || first.dead() {
		return "it is stopping", false
	}
	verb := "booting"
	select {
	case <-first.booted:
		verb = "running"
	default:
	}
	attached := fmt.Sprintf("; %d jobs attached", first.users)
	if first.job.image != image {
		return fmt.Sprintf("it is %s image %s, this job's label gives image %s", verb, first.job.image, image) + attached, true
	}
	if !reflect.DeepEqual(first.job.profile, prof) {
		return fmt.Sprintf("it is %s with profile %s %s", verb, first.job.profileName, s.profileSides(first.job.profileName, first.job.profile, prof)) + attached, true
	}
	for _, between := range line[at+1:] {
		if between == vm {
			break
		}
		if between.job.image != image {
			return "a job with another image is waiting for it to stop", true
		}
		if !reflect.DeepEqual(between.job.profile, prof) {
			return "a job with another copy of the profile, from a reload of the config, is waiting for it to stop", true
		}
	}
	switch l, _ := s.behind(first, nil); {
	case l.Disk != "":
		return "another job is waiting for its disk " + l.Disk + attached, false
	case l.Memory:
		return "another job is waiting for memory" + attached, false
	}
	return "another job is waiting for one of its disks" + attached, false
}

// profileSides says which of vm, a shared VM's copy of the profile name,
// and job, a job's, is the config's current one, the reloaded side: a job
// created before a reload can meet a VM booted after it.
func (s *Server) profileSides(name string, vm, job config.Profile) string {
	current, _ := s.profiles.Lookup(name)
	switch {
	case reflect.DeepEqual(job, current):
		return "as it was before the config was reloaded, and this job has the reloaded profile"
	case reflect.DeepEqual(vm, current):
		return "as reloaded after this job was created, and this job has the profile as it was before the reload"
	default:
		return "as one load of the config had it, and this job has it as another, neither the current one"
	}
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
func (s *Server) sharedID(id string) bool { return s.sharedByID(id) != nil }

// sharedByID returns the shared VM whose id is id, nil if none. s.mu is
// held.
func (s *Server) sharedByID(id string) *sharedVM {
	for _, chain := range s.shared {
		for _, vm := range chain {
			if vm.job.id == id {
				return vm
			}
		}
	}
	return nil
}

// holderNames names each of ids, the jobs holding a disk, for a progress
// line: a shared VM as shared VM <profile> (<id>), a job by its id.
func (s *Server) holderNames(ids []string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = id
		if vm := s.sharedByID(id); vm != nil {
			names[i] = fmt.Sprintf("shared VM %s (%s)", vm.job.profileName, id)
		}
	}
	return names
}

// runShared is vm's owner: it boots vm, sending its progress lines to the
// jobs waiting on it, then waits until its last job has detached, or it
// has died, and tears it down as Remove tears down a job: flushed, unless it
// died, its job process reaped, its admission released, its logs kept or
// deleted. by names the job whose arrival booted it.
func (s *Server) runShared(vm *sharedVM, by string) {
	defer s.sharedVMs.Done()
	defer close(vm.stopped)
	// It leaves its profile's VMs once it has stopped, so a VM waiting
	// for it says so until then.
	defer s.forget(vm)
	j := vm.job
	log := s.log.With("env", j.id)
	log.Info("booting a shared VM", "profile", j.profileName, "image", j.image, "hostname", j.hostname, "for", by)
	p := &progress{ctx: j.ctx, begin: time.Now(), log: log, sink: vm.publish}
	img, err := s.bootShared(j, p)
	if err != nil {
		// Torn down before the jobs waiting on it see the failure, as a
		// failed Start's job is before Start returns: the next job never
		// meets its disks still held.
		if isClosed(vm.stop) {
			log.Info("the shared VM's boot is cancelled: no job waits on it any more")
		} else {
			log.Error("the shared VM failed to boot", "err", withoutOutput(err))
		}
		s.retire(vm)
		s.teardown(vm)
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
	s.teardown(vm)
}

// admitted records that vm's boot has been admitted: it holds its
// profile's turn, and its jobs waiting for it stop waiting.
func (s *Server) admitted(vm *sharedVM) {
	s.mu.Lock()
	vm.admitted = true
	s.mu.Unlock()
	vm.add(bootLine{admitted: true})
}

// teardown removes vm's job. A kill that fails leaves the VM perhaps
// running, so it keeps its admission, its profile's turn included, for as
// long as the plugin runs, as a job's does: no shared VM of the profile
// boots again, and each that waits says which VM holds the turn (admit).
// That is an error the operator must see.
func (s *Server) teardown(vm *sharedVM) {
	_ = s.remove(context.Background(), vm.job)
	if vm.job.proc != nil {
		s.log.Error("the shared VM could not be killed: it keeps its disks, its memory and its profile's turn, so no other shared VM of the profile boots while the plugin runs",
			"env", vm.job.id, "profile", vm.job.profileName)
	}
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

// retire has vm take no more jobs, so the next job boots a fresh one.
func (s *Server) retire(vm *sharedVM) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vm.stopping = true
}

// forget takes vm, which has stopped, out of its profile's VMs, and
// regroups the VMs left: one may have waited only for it.
func (s *Server) forget(vm *sharedVM) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := vm.job.profileName
	chain := slices.DeleteFunc(s.shared[name], func(v *sharedVM) bool { return v == vm })
	if len(chain) == 0 {
		delete(s.shared, name)
		return
	}
	s.shared[name] = chain
	s.regroup(name)
}

// detach ends j's use of its shared VM. When j was its last user, the VM
// takes no more jobs, its boot is cancelled if it still boots, and its owner
// stops it: detach then returns a channel that closes once it has stopped.
// j.mu is held.
func (s *Server) detach(j *job) <-chan struct{} {
	if j.vm == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A Start that ended as its VM's jobs moved holds the VM they moved
	// to.
	vm := movedTo(j.vm)
	j.vm, j.agent = nil, nil
	if vm.users--; vm.users > 0 {
		return nil
	}
	vm.stopping = true
	vm.stopOnce.Do(func() {
		close(vm.stop)
		vm.job.cancel()
	})
	// Out of the line, unless it holds the turn: a VM after it may have
	// waited only for it.
	s.regroup(vm.job.profileName)
	return vm.stopped
}

// startShared does Start's work on j, a job on a shared profile, which is
// locked: it attaches j to a shared VM of its profile, booting one when none
// takes it, sends the boot's progress lines while j waits for it, and
// begins j in the VM once it is ready. A job that waits for the VM before
// its own to stop says why as it begins to wait, and when its VM's boot is
// admitted, which is when that wait ends. It returns the VM's image. On
// error, the caller leaves the VM (leaveShared).
func (s *Server) startShared(ctx context.Context, j *job, p *progress) (imagecache.Image, error) {
	vm, booter, why, mismatch, err := s.attach(j) //nolint:contextcheck // the shared VM boots under its own context, never a job's (ADR 0006)
	if err != nil {
		return imagecache.Image{}, err
	}
	j.vm = vm
	var w *sharedWaiter
	if why != "" {
		w = s.waitForShared(j, vm, p, why, mismatch)
	}
	err = s.awaitShared(ctx, j, p, booter, w)
	if w != nil {
		w.ended(err)
	}
	// Its jobs may have moved to the VM before it.
	booter = booter && j.vm == vm
	vm = j.vm
	name, id := j.profileName, vm.job.id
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

// awaitShared waits for j's shared VM to be ready, sending the lines of
// its boot, those of a VM j's VM's jobs moved to after it, and w's lines
// when j waits for the VM before its own (w not nil): the got line at its
// VM's admission, which, for a VM already running, is as j attaches. It
// returns the boot's error, or ctx's, and sets j.vm to the VM j is a user
// of. booter says j's arrival booted the VM.
func (s *Server) awaitShared(ctx context.Context, j *job, p *progress, booter bool, w *sharedWaiter) error {
	var admitted func()
	if w != nil {
		admitted = w.got
	}
	for {
		vm := j.vm
		if isClosed(vm.moved) {
			s.mu.Lock()
			j.vm = movedTo(vm)
			s.mu.Unlock()
			if w != nil {
				w.vm = j.vm
			}
			booter = false
			continue
		}
		name, id := j.profileName, vm.job.id
		if isClosed(vm.booted) {
			// Its boot's progress is the jobs' that waited on it: this
			// job sees only its own lines, and none of a boot that failed.
			if vm.bootErr != nil {
				return vm.bootErr
			}
			s.mu.Lock()
			others := vm.users - 1
			s.mu.Unlock()
			if admitted != nil {
				admitted()
			}
			p.line("attaching to running shared VM %s (%s); %d other jobs in it", name, id, others)
			return nil
		}
		if booter {
			p.line("booting shared VM %s (%s)", name, id)
		} else {
			p.line("waiting for shared VM %s (%s), which another job is booting", name, id)
		}
		if err := vm.follow(ctx, p, admitted); !errors.Is(err, errMoved) {
			return err
		}
	}
}

// sharedWaiter is a job's wait for the shared VM before its own to stop.
type sharedWaiter struct {
	s     *Server
	j     *job
	vm    *sharedVM
	p     *progress
	begin time.Time
	done  bool
}

// waitForShared begins j's wait, in vm, for the shared VM before it to stop,
// and says why in a progress line and the plugin's log: a warn too when the
// reason is another image or another copy of the profile (mismatch), the
// operator's to fix.
func (s *Server) waitForShared(j *job, vm *sharedVM, p *progress, why string, mismatch bool) *sharedWaiter {
	p.line("waiting for shared VM %s: %s", j.profileName, why)
	s.log.Info("waiting for shared VM", "env", j.id, "profile", j.profileName, "shared_vm", vm.job.id, "image", j.image, "why", why)
	if mismatch {
		s.log.Warn("a job waits for its shared VM to stop, which runs another image or another copy of the profile: the profile's jobs take turns",
			"env", j.id, "profile", j.profileName, "image", j.image, "why", why)
	}
	return &sharedWaiter{s: s, j: j, vm: vm, p: p, begin: time.Now()}
}

// got ends the wait: the job's VM's boot is admitted.
func (w *sharedWaiter) got() {
	if w.done {
		return
	}
	w.done = true
	took := time.Since(w.begin)
	w.p.line("got shared VM %s (image %s) after %s", w.j.profileName, w.j.image, seconds(took))
	w.s.log.Info("got shared VM", "env", w.j.id, "profile", w.j.profileName, "shared_vm", w.vm.job.id, "took", took.Round(time.Millisecond))
}

// ended logs a wait that ended with err before the job's VM was admitted.
func (w *sharedWaiter) ended(err error) {
	if w.done {
		return
	}
	w.done = true
	w.s.log.Info("stopped waiting for shared VM", "env", w.j.id, "profile", w.j.profileName, "shared_vm", w.vm.job.id,
		"took", time.Since(w.begin).Round(time.Millisecond), "err", err)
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
