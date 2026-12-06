// SPDX-License-Identifier: GPL-3.0-or-later

package plugin

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/config"
	pluginv1alpha "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/plugin/v1alpha"
	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
	jobv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/job/v1"
)

// sharedLabel is the label argument of the shared profile's jobs.
const sharedLabel = testImage + ";profile=shared"

// sharedProfiles gives srv the shared profile, shared, whose isolation is
// none, and returns it.
func sharedProfiles(srv *Server) config.Profile {
	p := config.BuiltinProfile()
	p.Isolation, p.WorkdirParent = config.IsolationNone, config.DefaultWorkdirParent
	srv.SetProfiles(config.Profiles{"shared": p})
	return p
}

// createShared creates a job on c with the label argument label, and returns
// Create's response.
func createShared(t *testing.T, c pluginv1alpha.BackendPluginClient, label string) *pluginv1alpha.CreateResponse {
	t.Helper()
	resp, err := c.Create(testContext(t), &pluginv1alpha.CreateRequest{Name: "build", LabelArg: label})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// startShared starts id on c to its end, and returns its progress lines.
func startShared(t *testing.T, c pluginv1alpha.BackendPluginClient, id string) []string {
	t.Helper()
	r := startInBackground(testContext(t), c, id)
	if err := r.result(t); err != nil {
		t.Fatalf("Start of %s: %v", id, err)
	}
	return r.remaining()
}

// sharedVMOf returns srv's shared VM of the profile name, nil when none takes
// jobs.
func sharedVMOf(srv *Server, name string) *sharedVM {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.shared[name]
}

// sharedAgent is the agent of a shared VM: it records the jobs begun and
// ended in it, and the job each Exec and copy names.
type sharedAgent struct {
	fakeAgent

	// flushEntered, when set, has each Flush report on it, and
	// flushRelease, when set, holds it until it closes.
	flushEntered chan struct{}
	flushRelease chan struct{}

	mu      sync.Mutex
	begun   []*agentv1.BeginJobRequest
	ended   []string
	calls   []string
	flushes int
}

// Flush counts the flushes of the VM.
func (a *sharedAgent) Flush(ctx context.Context, _ *agentv1.FlushRequest) (*agentv1.FlushResponse, error) {
	a.mu.Lock()
	a.flushes++
	a.mu.Unlock()
	if a.flushEntered != nil {
		a.flushEntered <- struct{}{}
	}
	if a.flushRelease != nil {
		select {
		case <-a.flushRelease:
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	return &agentv1.FlushResponse{}, nil
}

func (a *sharedAgent) flushCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.flushes
}

func (a *sharedAgent) BeginJob(_ context.Context, req *agentv1.BeginJobRequest) (*agentv1.BeginJobResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.begun = append(a.begun, req)
	return &agentv1.BeginJobResponse{}, nil
}

func (a *sharedAgent) EndJob(_ context.Context, req *agentv1.EndJobRequest) (*agentv1.EndJobResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ended = append(a.ended, req.GetJobId())
	return &agentv1.EndJobResponse{}, nil
}

func (a *sharedAgent) record(call, job string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, call+" "+job)
}

func (a *sharedAgent) Exec(req *agentv1.ExecRequest, stream agentv1.AgentService_ExecServer) error {
	a.record("exec", req.GetJobId())
	return a.fakeAgent.Exec(req, stream)
}

func (a *sharedAgent) CopyOut(req *agentv1.CopyOutRequest, stream agentv1.AgentService_CopyOutServer) error {
	a.record("copy out", req.GetJobId())
	return a.fakeAgent.CopyOut(req, stream)
}

func (a *sharedAgent) endedJobs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.ended)
}

// Create on a shared label returns an act path and a temp directory of the
// job's own, different for two jobs, and the shared VM's hostname; a job
// with services, or with its own container: image, fails with
// FailedPrecondition, naming the label, and the image.
func TestCreateOnASharedLabel(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, &fakeCache{}, &fakeLauncher{})
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	var acts, temps []string
	for range 2 {
		resp := createShared(t, c, sharedLabel)
		id := resp.GetEnvironmentId()
		if want := "/run/runner-microvm/jobs/" + id + "/act"; resp.GetActPath() != want {
			t.Errorf("act path %q, want %q", resp.GetActPath(), want)
		}
		if want := "/run/runner-microvm/jobs/" + id + "/tmp"; resp.GetTempPath() != want {
			t.Errorf("temp path %q, want %q", resp.GetTempPath(), want)
		}
		if resp.GetToolCachePath() != toolCachePath || resp.GetRootPath() != "/" {
			t.Errorf("tool cache %q and root %q, want the fixed ones", resp.GetToolCachePath(), resp.GetRootPath())
		}
		acts, temps = append(acts, resp.GetActPath()), append(temps, resp.GetTempPath())
		j, err := srv.lookup(id)
		if err != nil {
			t.Fatal(err)
		}
		if j.hostname != "shared" {
			t.Errorf("the job's hostname is %q, want the shared VM's, shared", j.hostname)
		}
	}
	if acts[0] == acts[1] || temps[0] == temps[1] {
		t.Errorf("two jobs got the act paths %q and temp directories %q, want their own", acts, temps)
	}
	// The label's own image, sent as the job's, is no container: image.
	if _, err := c.Create(testContext(t), &pluginv1alpha.CreateRequest{LabelArg: sharedLabel, Image: testImage}); err != nil {
		t.Errorf("Create with the label's image: %v", err)
	}
	for name, tc := range map[string]struct {
		req  *pluginv1alpha.CreateRequest
		want []string
	}{
		"services": {
			&pluginv1alpha.CreateRequest{LabelArg: sharedLabel, Services: []*pluginv1alpha.ServiceContainer{{Name: "db", Image: "postgres:17"}}},
			[]string{`label "` + sharedLabel + `"`, "services", "shared profile shared"},
		},
		"container image": {
			&pluginv1alpha.CreateRequest{LabelArg: sharedLabel, Image: "node:22"},
			[]string{`label "` + sharedLabel + `"`, "container: image, node:22,", "shared profile shared"},
		},
		"container image on an empty label image": {
			&pluginv1alpha.CreateRequest{LabelArg: ";profile=shared", Image: "node:22"},
			[]string{`label ";profile=shared"`, "node:22"},
		},
	} {
		_, err := c.Create(testContext(t), tc.req)
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: Create = %v, want FailedPrecondition", name, err)
			continue
		}
		for _, w := range tc.want {
			if msg := status.Convert(err).Message(); !strings.Contains(msg, w) {
				t.Errorf("%s: Create's message %q doesn't name %q", name, msg, w)
			}
		}
	}
	if n := srv.jobCount(); n != 3 {
		t.Errorf("%d jobs in the table, want the 3 created", n)
	}
}

// Two jobs on one shared profile boot one VM, of the profile's shape and the
// label's image, under the shared VM's own id: the first boots it and the
// second attaches. The memory budget takes the VM's memory once. Each job is
// begun in the VM with its own paths, its calls name it, and its Remove ends
// it there; the VM stops, its admission released and its files deleted,
// when the second job is removed, not the first.
func TestSharedJobsRunInOneVM(t *testing.T) {
	t.Parallel()
	agent := &sharedAgent{}
	launcher := &fakeLauncher{agent: agent}
	srv := newTestServer(t, &fakeCache{}, launcher)
	withBudget(srv, 1024)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	first, second := createShared(t, c, sharedLabel), createShared(t, c, sharedLabel)

	lines := startShared(t, c, first.GetEnvironmentId())
	vm := sharedVMOf(srv, "shared")
	if vm == nil {
		t.Fatal("no shared VM takes jobs after the first job's Start")
	}
	vmID := vm.job.id
	if !strings.HasPrefix(vmID, "shared-") {
		t.Errorf("the shared VM's id is %q, want one of its own, shared-…", vmID)
	}
	wantLines(t, "the first job's", lines,
		`booting shared VM shared \(`+vmID+`\)`, "image "+regexp.QuoteMeta(testImage)+" ready", `VM shared \(2 CPUs, 1024 MiB\) ready`,
		"attached to shared VM shared, booted by this job", "started in")
	// The second job attaches to a running VM: its lines are its own,
	// none of the boot's.
	lines = startShared(t, c, second.GetEnvironmentId())
	wantOnlyLines(t, "the second job's", lines,
		`attaching to running shared VM shared \(`+vmID+`\); 1 other jobs in it`, "attached to shared VM shared, booted by another job", "started in")
	if n := launcher.launched(); n != 1 {
		t.Fatalf("%d job processes launched for two jobs on a shared profile, want 1", n)
	}
	launcher.mu.Lock()
	spec := launcher.specs[0]
	launcher.mu.Unlock()
	if spec.GetJob() != vmID || len(spec.GetVms()) != 1 || spec.GetVms()[0].GetName() != "shared" || spec.GetVms()[0].GetBoot().GetHostname() != "shared" {
		t.Errorf("the shared VM's job spec: job %q, VMs %v; want job %s, one VM named and with the hostname shared", spec.GetJob(), spec.GetVms(), vmID)
	}
	// Attached jobs take nothing: 1 MiB is not free either.
	wantHeld(t, srv, 1)

	agent.mu.Lock()
	begun := slices.Clone(agent.begun)
	agent.mu.Unlock()
	if len(begun) != 2 {
		t.Fatalf("%d jobs begun in the VM, want 2", len(begun))
	}
	for i, resp := range []*pluginv1alpha.CreateResponse{first, second} {
		b, id := begun[i], resp.GetEnvironmentId()
		if b.GetJobId() != id || b.GetActPath() != resp.GetActPath() || b.GetTempDir() != resp.GetTempPath() || b.GetWorkdirParent() != "/workspace" {
			t.Errorf("BeginJob %v, want job %s with Create's act path %s and temp directory %s, and /workspace", b, id, resp.GetActPath(), resp.GetTempPath())
		}
	}
	if _, err := execAll(t, c, &pluginv1alpha.ExecRequest{EnvironmentId: second.GetEnvironmentId(), Command: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := copyOut(t, c, first.GetEnvironmentId(), "/workspace"); err != nil {
		t.Fatal(err)
	}
	agent.mu.Lock()
	calls := slices.Clone(agent.calls)
	agent.mu.Unlock()
	if want := []string{"exec " + second.GetEnvironmentId(), "copy out " + first.GetEnvironmentId()}; !slices.Equal(calls, want) {
		t.Errorf("the agent's calls %q, want %q", calls, want)
	}

	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: first.GetEnvironmentId()}); err != nil {
		t.Fatal(err)
	}
	if got := agent.endedJobs(); !slices.Equal(got, []string{first.GetEnvironmentId()}) {
		t.Errorf("jobs ended in the VM %q, want the first", got)
	}
	if n := launcher.alive(); n != 1 {
		t.Errorf("%d job processes alive after the first job's Remove, want the shared VM's", n)
	}
	wantHeld(t, srv, 1)
	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: second.GetEnvironmentId()}); err != nil {
		t.Fatal(err)
	}
	if got := agent.endedJobs(); len(got) != 2 || got[1] != second.GetEnvironmentId() {
		t.Errorf("jobs ended in the VM %q, want the second last", got)
	}
	if n := launcher.alive(); n != 0 {
		t.Errorf("%d job processes alive after the last job's Remove, want the shared VM stopped", n)
	}
	wantFree(t, srv, 1024)
	if files := jobFiles(t, srv, vmID); len(files) > 0 {
		t.Errorf("the stopped shared VM's files are left: %q", files)
	}
	if vm := sharedVMOf(srv, "shared"); vm != nil {
		t.Errorf("shared VM %s still takes jobs after its stop", vm.job.id)
	}
}

// wantLines fails t unless lines, a Start's progress lines, hold a line
// matching each of want, in order.
func wantLines(t *testing.T, what string, lines []string, want ...string) {
	t.Helper()
	i := 0
	for _, l := range lines {
		if i < len(want) && regexp.MustCompile(at+want[i]).MatchString(l) {
			i++
		}
	}
	if i < len(want) {
		t.Errorf("%s progress lines %q: no line matching %q in order", what, lines, want[i])
	}
}

// wantOnlyLines fails t unless lines, a Start's progress lines, are one
// line matching each of want, in order, and no other.
func wantOnlyLines(t *testing.T, what string, lines []string, want ...string) {
	t.Helper()
	ok := len(lines) == len(want)
	for i := 0; ok && i < len(want); i++ {
		ok = regexp.MustCompile(at + want[i]).MatchString(lines[i])
	}
	if !ok {
		t.Errorf("%s progress lines %q, want only lines matching %q", what, lines, want)
	}
}

// copyOut runs CopyOut of path on id to its end.
func copyOut(t *testing.T, c pluginv1alpha.BackendPluginClient, id, path string) ([]byte, error) {
	t.Helper()
	stream, err := c.CopyOut(testContext(t), &pluginv1alpha.CopyOutRequest{EnvironmentId: id, SrcPath: path})
	if err != nil {
		return nil, err
	}
	var b []byte
	for {
		chunk, err := stream.Recv()
		if err != nil {
			if status.Code(err) == codes.OK || err.Error() == "EOF" {
				return b, nil
			}
			return b, err
		}
		b = append(b, chunk.GetData()...)
	}
}

// Cancelling the Start of the job whose arrival booted a shared VM doesn't
// cancel the boot: a second job waiting on it sees its progress lines and
// starts in the one VM.
func TestCancellingTheBootingStartKeepsTheBoot(t *testing.T) {
	t.Parallel()
	cache := &fakeCache{block: true, entered: make(chan string, 1), release: make(chan struct{})}
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, cache, launcher)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	booter, waiter := createShared(t, c, sharedLabel).GetEnvironmentId(), createShared(t, c, sharedLabel).GetEnvironmentId()

	ctx, cancel := context.WithCancel(testContext(t))
	booting := startInBackground(ctx, c, booter)
	if l := booting.next(t); !regexp.MustCompile(at + `booting shared VM shared`).MatchString(l) {
		t.Fatalf("the booting job's first line %q, want booting", l)
	}
	vmJob := within(t, cache.entered, "the shared VM's image's Acquire")
	waiting := startInBackground(testContext(t), c, waiter)
	if l := waiting.next(t); !regexp.MustCompile(at + `waiting for shared VM shared \(` + vmJob + `\), which another job is booting`).MatchString(l) {
		t.Fatalf("the waiting job's first line %q, want waiting for the boot", l)
	}
	cancel()
	if err := booting.result(t); status.Code(err) != codes.Canceled {
		t.Fatalf("the cancelled Start = %v, want Canceled", err)
	}
	close(cache.release)
	if err := waiting.result(t); err != nil {
		t.Fatalf("the waiting job's Start = %v, want it started", err)
	}
	wantLines(t, "the waiting job's", waiting.remaining(),
		"image "+regexp.QuoteMeta(testImage)+" ready", `VM shared \(2 CPUs, 1024 MiB\) ready`, "attached to shared VM shared, booted by another job")
	if n := launcher.launched(); n != 1 {
		t.Errorf("%d job processes launched, want the one shared VM's", n)
	}
	if _, err := execAll(t, c, &pluginv1alpha.ExecRequest{EnvironmentId: waiter, Command: []string{"true"}}); err != nil {
		t.Errorf("Exec on the waiting job: %v", err)
	}
	// The cancelled job's Remove leaves the VM to the other.
	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: booter}); err != nil {
		t.Fatal(err)
	}
	if n := launcher.alive(); n != 1 {
		t.Errorf("%d job processes alive, want the shared VM's", n)
	}
}

// Every job's Start leaving a booting shared VM cancels its boot, and stops
// it: nothing is left running.
func TestASharedVMNoJobWaitsOnStops(t *testing.T) {
	t.Parallel()
	cache := &fakeCache{block: true, entered: make(chan string, 1), release: make(chan struct{})}
	launcher := &fakeLauncher{}
	srv := newTestServer(t, cache, launcher)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	id := createShared(t, c, sharedLabel).GetEnvironmentId()
	ctx, cancel := context.WithCancel(testContext(t))
	r := startInBackground(ctx, c, id)
	vmJob := within(t, cache.entered, "the shared VM's image's Acquire")
	cancel()
	if err := r.result(t); status.Code(err) != codes.Canceled {
		t.Fatalf("Start = %v, want Canceled", err)
	}
	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: id}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if n := launcher.launched(); n != 0 {
		t.Errorf("%d job processes launched for a boot nobody waits on, want none", n)
	}
	for _, dir := range []string{srv.jobStateDir(vmJob), filepath.Join(srv.cfg.Dirs.Runtime, vmJob)} {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the cancelled shared VM's %s is left: %v", dir, err)
		}
	}
}

// While a shared VM runs, a job whose label gives another image, or that
// was created after a reload changed the profile, fails Create with
// FailedPrecondition naming both; once the VM stops, both are created.
func TestSharedVMKeepsItsImageAndProfile(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, &fakeCache{}, &fakeLauncher{agent: &sharedAgent{}})
	prof := sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	id := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, id)
	other := "docker.io/library/debian:13"
	_, err := c.Create(testContext(t), &pluginv1alpha.CreateRequest{LabelArg: other + ";profile=shared"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Create with another image = %v, want FailedPrecondition", err)
	}
	if msg := status.Convert(err).Message(); !strings.Contains(msg, "running image "+testImage) || !strings.Contains(msg, "gives image "+other) {
		t.Errorf("Create's message %q names not both images", msg)
	}
	reloaded := prof
	reloaded.CPUs = 4
	srv.SetProfiles(config.Profiles{"shared": reloaded})
	_, err = c.Create(testContext(t), &pluginv1alpha.CreateRequest{LabelArg: sharedLabel})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "before the config was reloaded") {
		t.Fatalf("Create after a reload changed the profile = %v, want FailedPrecondition naming the reload", err)
	}
	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: id}); err != nil {
		t.Fatal(err)
	}
	createShared(t, c, sharedLabel)
	createShared(t, c, other+";profile=shared")
}

// Two jobs created before any shared VM runs, which differ in their image or
// in their profile copy, are both created; the Start of the one that comes
// second fails with FailedPrecondition naming both sides, the reloaded one
// the VM's or the job's.
func TestSharedConflictAtStart(t *testing.T) {
	t.Parallel()
	other := "docker.io/library/debian:13"
	for name, tc := range map[string]struct {
		// reload reloads the profile between the jobs' Creates.
		reload bool
		label  string
		// secondFirst starts the second job created first.
		secondFirst bool
		want        string
	}{
		"image":                  {label: other + ";profile=shared", want: "is running image " + testImage + ", and this job's label gives image " + other},
		"reloaded for the job":   {reload: true, label: sharedLabel, want: "as it was before the config was reloaded, and this job has the reloaded profile"},
		"reloaded before the VM": {reload: true, label: sharedLabel, secondFirst: true, want: "as reloaded after this job was created, and this job has the profile as it was before the reload"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			launcher := &fakeLauncher{agent: &sharedAgent{}}
			srv := newTestServer(t, &fakeCache{}, launcher)
			prof := sharedProfiles(srv)
			c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
			first := createShared(t, c, sharedLabel).GetEnvironmentId()
			if tc.reload {
				reloaded := prof
				reloaded.CPUs = 4
				srv.SetProfiles(config.Profiles{"shared": reloaded})
			}
			second := createShared(t, c, tc.label).GetEnvironmentId()
			booter, refused := first, second
			if tc.secondFirst {
				booter, refused = second, first
			}
			startShared(t, c, booter)
			err := startInBackground(testContext(t), c, refused).result(t)
			msg := status.Convert(err).Message()
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(msg, tc.want) || !strings.HasPrefix(msg, `label "`+tc.label+`": shared VM shared `) {
				t.Fatalf("the second Start = %v, want FailedPrecondition with the label, then %q", err, tc.want)
			}
			if n := launcher.launched(); n != 1 {
				t.Errorf("%d job processes launched, want the one shared VM's", n)
			}
			for _, id := range []string{first, second} {
				if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: id}); err != nil {
					t.Errorf("Remove %s: %v", id, err)
				}
			}
		})
	}
}

// A shared VM that exits fails every job in it at its next call with the
// VM's exit and last output, as a job whose VM died; the next job boots a
// fresh VM, and the dead one is torn down.
func TestASharedVMThatExits(t *testing.T) {
	t.Parallel()
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, &fakeCache{}, launcher)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	ids := []string{createShared(t, c, sharedLabel).GetEnvironmentId(), createShared(t, c, sharedLabel).GetEnvironmentId()}
	for _, id := range ids {
		startShared(t, c, id)
	}
	vm := sharedVMOf(srv, "shared")
	launcher.die(t, vm.job.id, &jobv1.Event{Event: &jobv1.Event_VmExited{VmExited: &jobv1.VMExited{
		ExitCode: 3, ConsoleTail: "the daemon exited\n", LogTail: "the VM log",
	}}})
	want := "VM shared exited (3)\nVM log:\nthe VM log\nconsole:\nthe daemon exited"
	for _, id := range ids {
		_, err := execAll(t, c, &pluginv1alpha.ExecRequest{EnvironmentId: id, Command: []string{"true"}})
		wantGone(t, "Exec on "+id, err, want)
	}
	<-vm.stopped
	if n := launcher.alive(); n != 0 {
		t.Errorf("%d job processes alive after the shared VM died, want it torn down", n)
	}
	next := createShared(t, c, sharedLabel).GetEnvironmentId()
	lines := startShared(t, c, next)
	wantLines(t, "the next job's", lines, "booting shared VM shared")
	if n := launcher.launched(); n != 2 {
		t.Errorf("%d job processes launched, want a fresh shared VM's after the first died", n)
	}
	for _, id := range append(ids, next) {
		if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: id}); err != nil {
			t.Errorf("Remove %s: %v", id, err)
		}
	}
}

// A shared VM that fails to boot fails the Start of every job waiting on
// it, naming the VM, and is torn down; the next job boots a fresh one.
func TestASharedVMThatFailsToBoot(t *testing.T) {
	t.Parallel()
	launcher := &fakeLauncher{does: exitsDuringBoot}
	srv := newTestServer(t, &fakeCache{}, launcher)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	id := createShared(t, c, sharedLabel).GetEnvironmentId()
	r := startInBackground(testContext(t), c, id)
	err := r.result(t)
	if status.Code(err) != codes.FailedPrecondition || !regexp.MustCompile(`^shared VM shared \(shared-[0-9a-f]+\): VM shared exited during boot \(1\)`).MatchString(status.Convert(err).Message()) {
		t.Fatalf("Start = %v, want FailedPrecondition naming the shared VM's exit", err)
	}
	if n := launcher.alive(); n != 0 {
		t.Errorf("%d job processes alive after the boot failed", n)
	}
	launcher.mu.Lock()
	launcher.does = boots
	launcher.mu.Unlock()
	startShared(t, c, createShared(t, c, sharedLabel).GetEnvironmentId())
	if n := launcher.launched(); n != 2 {
		t.Errorf("%d job processes launched, want a fresh shared VM's", n)
	}
}

// sharedProfileWithDisk gives srv the shared profile, shared, with a
// read-write disk.
func sharedProfileWithDisk(t *testing.T, srv *Server) {
	t.Helper()
	p := config.BuiltinProfile()
	p.Isolation, p.WorkdirParent = config.IsolationNone, config.DefaultWorkdirParent
	p.Disks = []config.Disk{{Source: diskFile(t, "rw.ext4"), Target: "/data", ReadWrite: true}}
	srv.SetProfiles(config.Profiles{"shared": p})
}

// Close ends every job in a shared VM and stops the VM, flushed, as it has
// read-write storage.
func TestCloseStopsASharedVM(t *testing.T) {
	t.Parallel()
	agent := &sharedAgent{}
	launcher := &fakeLauncher{agent: agent}
	srv := newTestServer(t, &fakeCache{}, launcher)
	sharedProfileWithDisk(t, srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	id := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, id)
	if err := srv.Close(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if got := agent.endedJobs(); !slices.Equal(got, []string{id}) {
		t.Errorf("jobs ended in the VM %q, want %s", got, id)
	}
	if n := agent.flushCount(); n != 1 {
		t.Errorf("the shared VM was flushed %d times at Close, want once", n)
	}
	if n := launcher.alive(); n != 0 {
		t.Errorf("%d job processes alive after Close", n)
	}
}

// A shared VM with read-write storage is flushed once, at its stop after
// its last job's Remove, not at an earlier job's; the last Remove returns
// only once the VM has stopped, its flush done and its job process killed.
func TestTheLastRemoveStopsASharedVMFlushed(t *testing.T) {
	t.Parallel()
	agent := &sharedAgent{flushEntered: make(chan struct{}, 1), flushRelease: make(chan struct{})}
	launcher := &fakeLauncher{agent: agent}
	srv := newTestServer(t, &fakeCache{}, launcher)
	sharedProfileWithDisk(t, srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	first, second := createShared(t, c, sharedLabel).GetEnvironmentId(), createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	startShared(t, c, second)
	vm := sharedVMOf(srv, "shared")
	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: first}); err != nil {
		t.Fatal(err)
	}
	if n := agent.flushCount(); n != 0 {
		t.Errorf("the shared VM was flushed %d times at its first job's Remove, want none", n)
	}
	removed := make(chan error, 1)
	go func() {
		_, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: second})
		removed <- err
	}()
	within(t, agent.flushEntered, "the shared VM's flush")
	select {
	case err := <-removed:
		t.Fatalf("the last Remove returned (%v) while its VM was flushing", err)
	default:
	}
	close(agent.flushRelease)
	if err := within(t, removed, "the last Remove"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-vm.stopped:
	default:
		t.Error("the last Remove returned before its shared VM had stopped")
	}
	if n := agent.flushCount(); n != 1 {
		t.Errorf("the shared VM was flushed %d times, want once", n)
	}
	if n := launcher.alive(); n != 0 {
		t.Errorf("%d job processes alive after the last Remove", n)
	}
}

// lostReplyAgent is a shared VM's agent whose BeginJob begins the job, then
// holds its reply until the call is cancelled: the job is begun in the VM,
// but its Start never learns it.
type lostReplyAgent struct {
	sharedAgent
	entered chan string
}

func (a *lostReplyAgent) BeginJob(ctx context.Context, req *agentv1.BeginJobRequest) (*agentv1.BeginJobResponse, error) {
	if _, err := a.sharedAgent.BeginJob(ctx, req); err != nil {
		return nil, err
	}
	a.entered <- req.GetJobId()
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}

// A Start cancelled while its BeginJob is in flight ends the job in the
// VM: the agent may have begun it.
func TestAStartCancelledInBeginJobEndsTheJob(t *testing.T) {
	t.Parallel()
	agent := &lostReplyAgent{entered: make(chan string, 1)}
	launcher := &fakeLauncher{agent: agent}
	srv := newTestServer(t, &fakeCache{}, launcher)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	id := createShared(t, c, sharedLabel).GetEnvironmentId()
	ctx, cancel := context.WithCancel(testContext(t))
	r := startInBackground(ctx, c, id)
	if got := within(t, agent.entered, "BeginJob"); got != id {
		t.Fatalf("BeginJob of %s, want %s", got, id)
	}
	vm := sharedVMOf(srv, "shared")
	cancel()
	if err := r.result(t); status.Code(err) != codes.Canceled {
		t.Fatalf("Start = %v, want Canceled", err)
	}
	// Remove waits for the Start to have left the VM.
	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: id}); err != nil {
		t.Fatal(err)
	}
	if got := agent.endedJobs(); !slices.Equal(got, []string{id}) {
		t.Errorf("jobs ended in the VM %q, want %s, whose BeginJob's reply was lost", got, id)
	}
	// The failed Start left the VM without waiting for its stop.
	within(t, vm.stopped, "the shared VM's stop")
	if n := launcher.alive(); n != 0 {
		t.Errorf("%d job processes alive after the shared VM's stop", n)
	}
}
