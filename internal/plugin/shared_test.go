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

// sharedVMOf returns srv's last shared VM of the profile name, nil when
// none takes jobs.
func sharedVMOf(srv *Server, name string) *sharedVM {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	chain := srv.shared[name]
	if len(chain) == 0 || chain[len(chain)-1].stopping {
		return nil
	}
	return chain[len(chain)-1]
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

// nextLines fails t unless r's next progress lines match want, one each,
// in order, and returns the submatches of the last.
func nextLines(t *testing.T, what string, r *runningStart, want ...string) []string {
	t.Helper()
	var m []string
	for _, w := range want {
		l := r.next(t)
		if m = regexp.MustCompile(at + w).FindStringSubmatch(l); m == nil {
			t.Fatalf("%s progress line %q, want one matching %q", what, l, w)
		}
	}
	return m
}

// notEnded fails t if r has ended.
func notEnded(t *testing.T, what string, r *runningStart) {
	t.Helper()
	select {
	case err := <-r.done:
		t.Fatalf("%s ended early: %v", what, err)
	default:
	}
}

// removeJob removes id on c, failing t unless Remove succeeds.
func removeJob(t *testing.T, c pluginv1alpha.BackendPluginClient, id string) {
	t.Helper()
	if _, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: id}); err != nil {
		t.Fatalf("Remove %s: %v", id, err)
	}
}

// waitBehind waits until a job waits behind the job id in a disk queue or
// a turn, or for the memory it holds.
func waitBehind(t *testing.T, srv *Server, id string) {
	t.Helper()
	waitFor(t, "a job waiting behind "+id, func() bool {
		_, ok := srv.admission.Behind(id)
		return ok
	})
}

// With a shared VM running and holding a read-write disk, a job on a
// per-job profile wanting the disk waits, its line naming the shared VM as
// the holder; a shared-profile job arriving after it waits behind it,
// saying why, instead of attaching. Once the VM's job is removed, the VM
// stops, the per-job job gets the disk, and only once that is removed
// does the shared-profile job boot a VM of its own.
func TestAJobWantingASharedVMsDiskGetsItFirst(t *testing.T) {
	t.Parallel()
	disk := diskFile(t, "rw.ext4")
	shared := config.BuiltinProfile()
	shared.Isolation, shared.WorkdirParent = config.IsolationNone, config.DefaultWorkdirParent
	shared.Disks = []config.Disk{{Source: disk, Target: "/data", ReadWrite: true}}
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv, c, log := diskServer(t, launcher, config.Profiles{
		"shared": shared, "rw": diskProfile(config.Disk{Source: disk, Target: "/data", ReadWrite: true}),
	})
	quoted := regexp.QuoteMeta(disk)
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id

	perJob := createProfile(t, c, "rw")
	p := startInBackground(testContext(t), c, perJob)
	p.waiting(t, regexp.MustCompile(at+`waiting for disk `+quoted+` \(held by shared VM shared \(`+vm1+`\); 0 ahead\)\n$`))

	second := createShared(t, c, sharedLabel).GetEnvironmentId()
	r := startInBackground(testContext(t), c, second)
	m := nextLines(t, "the second shared job's", r,
		`waiting for shared VM shared: another job is waiting for its disk `+quoted+`; 1 jobs attached\n$`,
		`booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)
	vm2 := m[1]
	nextLines(t, "the second shared job's", r,
		"image "+regexp.QuoteMeta(testImage)+" ready",
		`waiting for disk `+quoted+` \(held by shared VM shared \(`+vm1+`\); 1 ahead\)\n$`)
	if !strings.Contains(log.String(), `msg="waiting for shared VM" env=`+second+` profile=shared shared_vm=`+vm2) {
		t.Errorf("the plugin's log lacks the second shared job's wait:\n%s", log)
	}
	if strings.Contains(log.String(), "level=WARN") {
		t.Errorf("a wait for a disk logged a warning:\n%s", log)
	}

	removeJob(t, c, first)
	nextLines(t, "the per-job job's", p, `got disk `+quoted+` after `)
	if err := p.result(t); err != nil {
		t.Fatalf("the per-job job's Start, once the shared VM stopped: %v", err)
	}
	if n := launcher.launched(); n != 2 {
		t.Fatalf("%d job processes launched, want the first shared VM's and the per-job job's", n)
	}
	notEnded(t, "the second shared job's Start, while the per-job job holds the disk,", r)

	removeJob(t, c, perJob)
	nextLines(t, "the second shared job's", r,
		`got disk `+quoted+` after `,
		`got shared VM shared \(image `+regexp.QuoteMeta(testImage)+`\) after \d+\.\d\ds\n$`,
		`VM shared \(2 CPUs, 1024 MiB\) ready`,
		`attached to shared VM shared, booted by this job`)
	if err := r.result(t); err != nil {
		t.Fatalf("the second shared job's Start: %v", err)
	}
	if n := launcher.launched(); n != 3 {
		t.Errorf("%d job processes launched, want a second shared VM's last", n)
	}
	if !strings.Contains(log.String(), `msg="got shared VM" env=`+second+` profile=shared shared_vm=`+vm2+` took=`) {
		t.Errorf("the plugin's log lacks the second shared job's got line:\n%s", log)
	}
	removeJob(t, c, second)
}

// A job whose label gives another image than the running shared VM's
// waits for it to stop, saying why, with a warn in the plugin's log, and
// boots a VM from its own image; a job arriving after it with the first
// image waits behind it, and boots a third VM once the second stops.
func TestAJobWithAnotherImageWaitsForTheSharedVM(t *testing.T) {
	t.Parallel()
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, &fakeCache{}, launcher)
	log := withBudget(srv, 0)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	other := "docker.io/library/debian:13"
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id

	second := createShared(t, c, other+";profile=shared").GetEnvironmentId()
	r2 := startInBackground(testContext(t), c, second)
	vm2 := nextLines(t, "the other image's", r2,
		`waiting for shared VM shared: it is running image `+regexp.QuoteMeta(testImage)+`, this job's label gives image `+regexp.QuoteMeta(other)+`; 1 jobs attached\n$`,
		`booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)[1]
	nextLines(t, "the other image's", r2, "image "+regexp.QuoteMeta(other)+" ready",
		`waiting for the turn of shared profile shared \(held by shared VM shared \(`+vm1+`\); 0 ahead\)\n$`)
	waitBehind(t, srv, vm1)

	third := createShared(t, c, sharedLabel).GetEnvironmentId()
	r3 := startInBackground(testContext(t), c, third)
	vm3 := nextLines(t, "the third job's", r3,
		`waiting for shared VM shared: a job with another image is waiting for it to stop\n$`,
		`booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)[1]
	nextLines(t, "the third job's", r3, "image "+regexp.QuoteMeta(testImage)+" ready",
		`waiting for the turn of shared profile shared \(held by shared VM shared \(`+vm1+`\); 1 ahead\)\n$`)
	waitBehind(t, srv, vm2)
	logged := log.String()
	for _, id := range []string{second, third} {
		if !regexp.MustCompile(`level=WARN msg="a job waits for its shared VM to stop, .*" env=` + id + ` profile=shared`).MatchString(logged) {
			t.Errorf("the plugin's log lacks a warn for %s:\n%s", id, logged)
		}
	}
	if n := launcher.launched(); n != 1 {
		t.Fatalf("%d job processes launched while the first VM runs, want 1", n)
	}

	removeJob(t, c, first)
	nextLines(t, "the other image's", r2,
		`got the turn of shared profile shared after \d+\.\d\ds\n$`,
		`got shared VM shared \(image `+regexp.QuoteMeta(other)+`\) after `,
		`VM shared \(2 CPUs, 1024 MiB\) ready`,
		`attached to shared VM shared, booted by this job`)
	if err := r2.result(t); err != nil {
		t.Fatalf("the other image's Start: %v", err)
	}
	if n := launcher.launched(); n != 2 {
		t.Fatalf("%d job processes launched, want the other image's VM second", n)
	}
	notEnded(t, "the third job's Start, while the other image's VM runs,", r3)

	removeJob(t, c, second)
	nextLines(t, "the third job's", r3, `got the turn of shared profile shared after `, `got shared VM shared \(image `+regexp.QuoteMeta(testImage)+`\) after `)
	for _, msg := range []string{`msg="waiting for turn" env=` + vm2 + ` profile=shared holders=` + vm1 + ` ahead=0`, `msg="got turn" env=` + vm3 + ` profile=shared took=`} {
		if !strings.Contains(log.String(), msg) {
			t.Errorf("the plugin's log lacks %s:\n%s", msg, log)
		}
	}
	if err := r3.result(t); err != nil {
		t.Fatalf("the third job's Start: %v", err)
	}
	if n := launcher.launched(); n != 3 {
		t.Errorf("%d job processes launched, want a third VM", n)
	}
	launcher.mu.Lock()
	jobs := []string{launcher.specs[0].GetJob(), launcher.specs[1].GetJob(), launcher.specs[2].GetJob()}
	launcher.mu.Unlock()
	if want := []string{vm1, vm2, vm3}; !slices.Equal(jobs, want) {
		t.Errorf("the VMs booted in the order %q, want %q", jobs, want)
	}
	removeJob(t, c, third)
}

// After a reload that changes the shared profile, a job with the reloaded
// profile waits for the VM running the profile as it was to stop, and
// boots with the reloaded one; a job created before the reload, meeting a
// VM booted after it, waits the same way. Each line names the reloaded
// side.
func TestAReloadedSharedProfileWaitsForTheVM(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// oldFirst boots the VM with the profile as it was.
		oldFirst bool
		want     string
		cpus     uint32
	}{
		"the job reloaded": {oldFirst: true, want: "as it was before the config was reloaded, and this job has the reloaded profile", cpus: 4},
		"the VM reloaded":  {want: "as reloaded after this job was created, and this job has the profile as it was before the reload", cpus: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			launcher := &fakeLauncher{agent: &sharedAgent{}}
			srv := newTestServer(t, &fakeCache{}, launcher)
			log := withBudget(srv, 0)
			prof := sharedProfiles(srv)
			c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
			old := createShared(t, c, sharedLabel).GetEnvironmentId()
			reloaded := prof
			reloaded.CPUs = 4
			srv.SetProfiles(config.Profiles{"shared": reloaded})
			current := createShared(t, c, sharedLabel).GetEnvironmentId()
			booter, waiter := current, old
			if tc.oldFirst {
				booter, waiter = old, current
			}
			startShared(t, c, booter)
			r := startInBackground(testContext(t), c, waiter)
			nextLines(t, "the waiting job's", r,
				`waiting for shared VM shared: it is running with profile shared `+tc.want+`; 1 jobs attached\n$`,
				`booting shared VM shared \(shared-[0-9a-f]+\)\n$`)
			if !strings.Contains(log.String(), `level=WARN msg="a job waits for its shared VM to stop, `) {
				t.Errorf("the plugin's log lacks the warn:\n%s", log)
			}
			removeJob(t, c, booter)
			if err := r.result(t); err != nil {
				t.Fatalf("the waiting job's Start: %v", err)
			}
			if got := cpusOfSpec(t, launcher, 1); got != tc.cpus {
				t.Errorf("the second VM has %d CPUs, want the waiting job's profile's %d", got, tc.cpus)
			}
			removeJob(t, c, waiter)
		})
	}
}

// A wait for a shared VM ends like any wait at Start: cancelling the
// Start ends it with Canceled, logged as stopped, and the drain with
// Unavailable; the VM nobody waits for any more never boots.
func TestAWaitForASharedVMEnds(t *testing.T) {
	t.Parallel()
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, &fakeCache{}, launcher)
	log := withBudget(srv, 0)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	other := "docker.io/library/debian:13" + ";profile=shared"
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id

	cancelled, drained := createShared(t, c, other).GetEnvironmentId(), createShared(t, c, other).GetEnvironmentId()
	ctx, cancel := context.WithCancel(testContext(t))
	r := startInBackground(ctx, c, cancelled)
	vm2 := nextLines(t, "the cancelled job's", r, `waiting for shared VM shared: it is running image `, `booting shared VM shared \((shared-[0-9a-f]+)\)`)[1]
	waitBehind(t, srv, vm1)
	cancel()
	if err := r.result(t); status.Code(err) != codes.Canceled {
		t.Fatalf("the cancelled waiting Start = %v, want Canceled", err)
	}
	// Remove waits for the cancelled Start to have returned.
	removeJob(t, c, cancelled)
	if !strings.Contains(log.String(), `msg="stopped waiting for shared VM" env=`+cancelled+` profile=shared shared_vm=`+vm2+` took=`) {
		t.Errorf("the cancelled wait was not logged as stopped:\n%s", log)
	}
	waitFor(t, "the cancelled wait's VM to stop", func() bool { _, ok := srv.admission.Behind(vm1); return !ok })

	r = startInBackground(testContext(t), c, drained)
	nextLines(t, "the drained job's", r, `waiting for shared VM shared: it is running image `)
	waitBehind(t, srv, vm1)
	srv.Drain()
	if err := r.result(t); status.Code(err) != codes.Unavailable {
		t.Fatalf("the waiting Start during the drain = %v, want Unavailable", err)
	}
	removeJob(t, c, drained)
	removeJob(t, c, first)
	if n := launcher.launched(); n != 1 {
		t.Errorf("%d job processes launched, want only the first VM's", n)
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

// A shared VM made because a job waited behind the running one for its
// disk waits for nothing once that job's wait ends: its jobs attach to the
// running VM, saying they got it, it leaves the line and its queues
// without booting, and a job arriving after attaches at once.
func TestAQueuedSharedVMWhoseReasonEndsMovesItsJobs(t *testing.T) {
	t.Parallel()
	disk := diskFile(t, "rw.ext4")
	shared := config.BuiltinProfile()
	shared.Isolation, shared.WorkdirParent = config.IsolationNone, config.DefaultWorkdirParent
	shared.Disks = []config.Disk{{Source: disk, Target: "/data", ReadWrite: true}}
	agent := &sharedAgent{}
	launcher := &fakeLauncher{agent: agent}
	srv, c, log := diskServer(t, launcher, config.Profiles{
		"shared": shared, "rw": diskProfile(config.Disk{Source: disk, Target: "/data", ReadWrite: true}),
	})
	quoted := regexp.QuoteMeta(disk)
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id

	perJob := createProfile(t, c, "rw")
	ctx, cancel := context.WithCancel(testContext(t))
	p := startInBackground(ctx, c, perJob)
	p.waiting(t, regexp.MustCompile(at+`waiting for disk `+quoted))

	second := createShared(t, c, sharedLabel).GetEnvironmentId()
	r := startInBackground(testContext(t), c, second)
	vm2 := nextLines(t, "the second shared job's", r,
		`waiting for shared VM shared: another job is waiting for its disk `+quoted+`; 1 jobs attached\n$`,
		`booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)[1]
	nextLines(t, "the second shared job's", r,
		"image "+regexp.QuoteMeta(testImage)+" ready",
		`waiting for disk `+quoted+` \(held by shared VM shared \(`+vm1+`\); 1 ahead\)\n$`)

	cancel()
	if err := p.result(t); status.Code(err) != codes.Canceled {
		t.Fatalf("the per-job job's cancelled Start = %v, want Canceled", err)
	}
	nextLines(t, "the second shared job's", r,
		`got shared VM shared \(image `+regexp.QuoteMeta(testImage)+`\) after \d+\.\d\ds\n$`,
		`attaching to running shared VM shared \(`+vm1+`\); 1 other jobs in it\n$`,
		`attached to shared VM shared, booted by another job\n$`)
	if err := r.result(t); err != nil {
		t.Fatalf("the second shared job's Start: %v", err)
	}
	if !strings.Contains(log.String(), `msg="the shared VM waits for nothing any more: its jobs attach to the VM before it" env=`+vm2+` profile=shared shared_vm=`+vm1+` jobs=1`) {
		t.Errorf("the plugin's log lacks the move:\n%s", log)
	}
	waitFor(t, "the queued VM to leave the line", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return len(srv.shared["shared"]) == 1
	})
	if _, ok := srv.admission.Behind(vm1); ok {
		t.Error("a job still waits behind the running VM once the queued one left")
	}
	if strings.Contains(log.String(), "failed to boot") {
		t.Errorf("the queued VM's cancelled boot logged a failure:\n%s", log)
	}

	third := createShared(t, c, sharedLabel).GetEnvironmentId()
	wantLines(t, "the third shared job's", startShared(t, c, third),
		`attaching to running shared VM shared \(`+vm1+`\); 2 other jobs in it\n$`)
	if n := launcher.launched(); n != 1 {
		t.Errorf("%d job processes launched, want only the running VM's", n)
	}
	agent.mu.Lock()
	begun := len(agent.begun)
	agent.mu.Unlock()
	if begun != 3 {
		t.Errorf("%d jobs begun in the running VM, want 3", begun)
	}
	for _, id := range []string{perJob, first, second, third} {
		removeJob(t, c, id)
	}
}

// With a shared VM running and holding the memory budget, a job on a
// per-job profile waits for memory, and a shared-profile job arriving after
// it waits behind it, saying why, instead of attaching: otherwise a steady
// stream of shared jobs would keep the memory from it, and from every job
// queued for memory after it. Once the per-job job's wait is cancelled, the
// queued shared job attaches to the running VM. Once a second per-job job
// waits and the VM's jobs are removed, the VM stops, the per-job job gets
// the memory, and the queued shared job boots a VM once that is removed.
func TestAJobWaitingForASharedVMsMemoryGetsItFirst(t *testing.T) {
	t.Parallel()
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, &fakeCache{}, launcher)
	log := withBudget(srv, 1024)
	shared := config.BuiltinProfile()
	shared.Isolation, shared.WorkdirParent = config.IsolationNone, config.DefaultWorkdirParent
	srv.SetProfiles(config.Profiles{"shared": shared, "small": diskProfile()})
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id
	memoryWait := regexp.MustCompile(at + `waiting for memory: needs 512 MiB, 0 of 1024 MiB free; 0 ahead\n$`)

	cancelled := createProfile(t, c, "small")
	ctx, cancel := context.WithCancel(testContext(t))
	p := startInBackground(ctx, c, cancelled)
	p.waiting(t, memoryWait)
	waitBehind(t, srv, vm1)

	second := createShared(t, c, sharedLabel).GetEnvironmentId()
	r := startInBackground(testContext(t), c, second)
	vm2 := nextLines(t, "the second shared job's", r,
		`waiting for shared VM shared: another job is waiting for memory; 1 jobs attached\n$`,
		`booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)[1]
	nextLines(t, "the second shared job's", r,
		"image "+regexp.QuoteMeta(testImage)+" ready",
		`waiting for the turn of shared profile shared \(held by shared VM shared \(`+vm1+`\); 0 ahead\)\n$`)

	cancel()
	if err := p.result(t); status.Code(err) != codes.Canceled {
		t.Fatalf("the per-job job's cancelled Start = %v, want Canceled", err)
	}
	nextLines(t, "the second shared job's", r,
		`got shared VM shared \(image `+regexp.QuoteMeta(testImage)+`\) after \d+\.\d\ds\n$`,
		`attaching to running shared VM shared \(`+vm1+`\); 1 other jobs in it\n$`)
	if err := r.result(t); err != nil {
		t.Fatalf("the second shared job's Start: %v", err)
	}
	if !strings.Contains(log.String(), `msg="the shared VM waits for nothing any more: its jobs attach to the VM before it" env=`+vm2+` profile=shared shared_vm=`+vm1+` jobs=1`) {
		t.Errorf("the plugin's log lacks the move:\n%s", log)
	}
	removeJob(t, c, cancelled)

	perJob := createProfile(t, c, "small")
	q := startInBackground(testContext(t), c, perJob)
	q.waiting(t, memoryWait)
	waitBehind(t, srv, vm1)
	third := createShared(t, c, sharedLabel).GetEnvironmentId()
	r3 := startInBackground(testContext(t), c, third)
	nextLines(t, "the third shared job's", r3,
		`waiting for shared VM shared: another job is waiting for memory; 2 jobs attached\n$`,
		`booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)
	nextLines(t, "the third shared job's", r3,
		"image "+regexp.QuoteMeta(testImage)+" ready",
		`waiting for the turn of shared profile shared \(held by shared VM shared \(`+vm1+`\); 0 ahead\)\n$`)

	removeJob(t, c, first)
	notEnded(t, "the per-job job's Start, while the shared VM keeps a job,", q)
	removeJob(t, c, second)
	nextLines(t, "the per-job job's", q, `got memory after `)
	if err := q.result(t); err != nil {
		t.Fatalf("the per-job job's Start, once the shared VM stopped: %v", err)
	}
	if n := launcher.launched(); n != 2 {
		t.Fatalf("%d job processes launched, want the first shared VM's and the per-job job's", n)
	}
	nextLines(t, "the third shared job's", r3,
		`got the turn of shared profile shared after `,
		`waiting for memory: needs 1024 MiB, 512 of 1024 MiB free; 0 ahead\n$`)
	notEnded(t, "the third shared job's Start, while the per-job job holds memory,", r3)

	removeJob(t, c, perJob)
	nextLines(t, "the third shared job's", r3,
		`got memory after `,
		`got shared VM shared \(image `+regexp.QuoteMeta(testImage)+`\) after \d+\.\d\ds\n$`,
		`VM shared \(2 CPUs, 1024 MiB\) ready`,
		`attached to shared VM shared, booted by this job`)
	if err := r3.result(t); err != nil {
		t.Fatalf("the third shared job's Start: %v", err)
	}
	if n := launcher.launched(); n != 3 {
		t.Errorf("%d job processes launched, want a second shared VM's last", n)
	}
	removeJob(t, c, third)
}

// A shared VM whose kill fails keeps its profile's turn: the next VM's
// jobs see it wait for the turn, naming the VM holding it, in their
// progress and the plugin's log, which has an error for the kill.
func TestATurnHeldByAnUnkilledSharedVMIsShown(t *testing.T) {
	t.Parallel()
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, &fakeCache{}, launcher)
	log := withBudget(srv, 0)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id
	launcher.setKillFails(1)
	removeJob(t, c, first)
	if !strings.Contains(log.String(), `level=ERROR msg="the shared VM could not be killed: it keeps its disks, its memory and its profile's turn, so no other shared VM of the profile boots while the plugin runs" env=`+vm1+` profile=shared`) {
		t.Errorf("the plugin's log lacks the failed kill's error:\n%s", log)
	}

	second := createShared(t, c, sharedLabel).GetEnvironmentId()
	ctx, cancel := context.WithCancel(testContext(t))
	r := startInBackground(ctx, c, second)
	nextLines(t, "the next job's", r,
		`booting shared VM shared \(shared-[0-9a-f]+\)\n$`,
		"image "+regexp.QuoteMeta(testImage)+" ready",
		`waiting for the turn of shared profile shared \(held by `+vm1+`; 0 ahead\)\n$`)
	if !regexp.MustCompile(`msg="waiting for turn" env=shared-[0-9a-f]+ profile=shared holders=` + vm1 + ` ahead=0`).MatchString(log.String()) {
		t.Errorf("the plugin's log lacks the wait for the turn:\n%s", log)
	}
	cancel()
	if err := r.result(t); status.Code(err) != codes.Canceled {
		t.Fatalf("the waiting Start = %v, want Canceled", err)
	}
	removeJob(t, c, second)
}

// The line's order is the turn's: a VM behind one still pulling its image
// boots only after it, however soon its own image is ready.
func TestSharedVMsTakeTheTurnInLineOrder(t *testing.T) {
	t.Parallel()
	other := "docker.io/library/debian:13"
	cache := &fakeCache{block: true, blockRefs: map[string]bool{other: true}, entered: make(chan string, 1), release: make(chan struct{})}
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, cache, launcher)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id

	second := createShared(t, c, other+";profile=shared").GetEnvironmentId()
	r2 := startInBackground(testContext(t), c, second)
	vm2 := nextLines(t, "the slow image's", r2, `waiting for shared VM shared: it is running image `, `booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)[1]
	within(t, cache.entered, "the slow image's Acquire")

	third := createShared(t, c, sharedLabel).GetEnvironmentId()
	r3 := startInBackground(testContext(t), c, third)
	vm3 := nextLines(t, "the cached image's", r3,
		`waiting for shared VM shared: a job with another image is waiting for it to stop\n$`,
		`booting shared VM shared \((shared-[0-9a-f]+)\)\n$`)[1]
	nextLines(t, "the cached image's", r3, "image "+regexp.QuoteMeta(testImage)+" ready")

	// The first VM stops while the second still pulls: the third, its
	// image ready, waits for the second.
	removeJob(t, c, first)
	close(cache.release)
	if err := r2.result(t); err != nil {
		t.Fatalf("the slow image's Start: %v", err)
	}
	notEnded(t, "the cached image's Start, while the slow image's VM runs,", r3)
	removeJob(t, c, second)
	if err := r3.result(t); err != nil {
		t.Fatalf("the cached image's Start: %v", err)
	}
	launcher.mu.Lock()
	var jobs []string
	for _, spec := range launcher.specs {
		jobs = append(jobs, spec.GetJob())
	}
	launcher.mu.Unlock()
	if want := []string{vm1, vm2, vm3}; !slices.Equal(jobs, want) {
		t.Errorf("the VMs booted in the order %q, want the line's, %q", jobs, want)
	}
	removeJob(t, c, third)
}

// A job meeting its shared VM's boot already failed fails with its error,
// and says nothing of attaching to it, nor that it got it: its wait is
// logged as stopped.
func TestAJobMeetingAFailedBootSaysNothingOfIt(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, &fakeCache{}, &fakeLauncher{})
	log := withBudget(srv, 0)
	booted := make(chan struct{})
	close(booted)
	boom := errors.New("the VM exited during boot")
	vm := &sharedVM{job: &job{id: "shared-00000001", profileName: "shared"}, booted: booted, bootErr: boom, moved: make(chan struct{}), changed: make(chan struct{})}
	j := &job{id: "job-1", profileName: "shared", image: testImage, vm: vm}
	var lines []string
	p := &progress{ctx: testContext(t), log: srv.log, sink: func(l string) { lines = append(lines, l) }}
	w := srv.waitForShared(j, vm, p, "it is running image x", false)
	lines = nil
	err := srv.awaitShared(testContext(t), j, p, false, w)
	w.ended(err)
	if !errors.Is(err, boom) {
		t.Errorf("awaitShared = %v, want the boot's error", err)
	}
	if len(lines) != 0 {
		t.Errorf("progress lines %q for a failed boot, want none", lines)
	}
	if logged := log.String(); strings.Contains(logged, `msg="got shared VM"`) || !strings.Contains(logged, `msg="stopped waiting for shared VM"`) {
		t.Errorf("the plugin's log has a got line, or no stopped one:\n%s", logged)
	}
}

// A shared VM whose admission is released, still tearing down, is not the
// VM a job arriving then waits for: the job boots the next VM, saying
// nothing of waiting.
func TestAJobAfterASharedVMsReleaseDoesNotWaitForIt(t *testing.T) {
	t.Parallel()
	cache := &fakeCache{releasing: make(chan string, 8), unrelease: make(chan struct{})}
	launcher := &fakeLauncher{agent: &sharedAgent{}}
	srv := newTestServer(t, cache, launcher)
	sharedProfiles(srv)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	first := createShared(t, c, sharedLabel).GetEnvironmentId()
	startShared(t, c, first)
	vm1 := sharedVMOf(srv, "shared").job.id

	removed := make(chan error, 1)
	go func() {
		_, err := c.Remove(testContext(t), &pluginv1alpha.RemoveRequest{EnvironmentId: first})
		removed <- err
	}()
	// The VM's admission is released before its image's.
	for job := ""; job != vm1; {
		job = within(t, cache.releasing, "a Release of the cache")
	}
	second := createShared(t, c, sharedLabel).GetEnvironmentId()
	lines := startShared(t, c, second)
	if len(lines) == 0 || !regexp.MustCompile(at+`booting shared VM shared \(shared-[0-9a-f]+\)\n$`).MatchString(lines[0]) {
		t.Errorf("the next job's lines %q, want it to boot a VM at once", lines)
	}
	for _, l := range lines {
		if strings.Contains(l, "waiting for shared VM") || strings.Contains(l, "got shared VM") {
			t.Errorf("the next job's line %q, want no wait for the VM tearing down", l)
		}
	}
	close(cache.unrelease)
	if err := within(t, removed, "the first job's Remove"); err != nil {
		t.Fatalf("Remove %s: %v", first, err)
	}
	removeJob(t, c, second)
}
