// SPDX-License-Identifier: GPL-3.0-or-later

package plugin

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/config"
	pluginv1alpha "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/plugin/v1alpha"
	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
	jobv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/job/v1"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/imagecache"
)

// commandProfile is the profile of the container_command tests, with cc
// as its container_command.
func commandProfile(srv *Server, cc config.ContainerCommand) {
	p := config.BuiltinProfile()
	p.ContainerCommand = cc
	srv.SetProfiles(config.Profiles{"cc": p})
}

// createOnCommandProfile creates a job named build on the cc profile, with
// services, on c, and returns its environment id.
func createOnCommandProfile(t *testing.T, c pluginv1alpha.BackendPluginClient, services ...*pluginv1alpha.ServiceContainer) string {
	t.Helper()
	resp, err := c.Create(testContext(t), &pluginv1alpha.CreateRequest{Name: "build", LabelArg: testImage + ";profile=cc", Services: services})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetEnvironmentId()
}

// Under container_command none, the job's container's boot config has no
// command and its agent gets no StartService, as before the key. Under
// image, its boot config has the image's Entrypoint followed by its Cmd,
// and its agent gets one StartService, with an empty env, after its Ping.
// A service is the same under both: its command in its boot config, and one
// StartService with its env. The job's container keeps the directories
// steps expect, and Exec still goes to it.
func TestContainerCommand(t *testing.T) {
	t.Parallel()
	argv := []string{"entrypoint.sh", "serve", "--port", "6379"}
	for _, tc := range []struct {
		cc         config.ContainerCommand
		service    *agentv1.Service
		containers string
	}{
		{config.ContainerCommandNone, nil, "Ping"},
		{config.ContainerCommandImage, &agentv1.Service{Argv: argv}, "Ping StartService map[]"},
	} {
		t.Run(tc.cc.String(), func(t *testing.T) {
			t.Parallel()
			agents := []*recordingAgent{{}, {execFails: true}}
			launcher := &fakeLauncher{vmAgents: map[int]agentv1.AgentServiceServer{0: agents[0], 1: agents[1]}}
			srv := newTestServer(t, &fakeCache{}, launcher)
			commandProfile(srv, tc.cc)
			c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
			id := createOnCommandProfile(t, c, &pluginv1alpha.ServiceContainer{Name: "db", Image: "postgres:17", Env: map[string]string{"PASSWORD": "s3cret"}})
			r := startInBackground(testContext(t), c, id)
			if err := r.result(t); err != nil {
				t.Fatal(err)
			}
			vms := specOf(t, launcher, id).GetVms()
			if len(vms) != 2 {
				t.Fatalf("the job spec has %d VMs, want 2", len(vms))
			}
			if got := vms[0].GetBoot().GetService(); !proto.Equal(got, tc.service) {
				t.Errorf("the job's container's command = %v, want %v", got, tc.service)
			}
			if n := len(vms[0].GetBoot().GetGuestDirs()); n != 3 {
				t.Errorf("the job's container has %d guest directories, want 3", n)
			}
			if got, want := vms[1].GetBoot().GetService(), (&agentv1.Service{Argv: argv}); !proto.Equal(got, want) {
				t.Errorf("the service's command = %v, want %v", got, want)
			}
			for i, want := range []string{tc.containers, "Ping StartService map[PASSWORD:s3cret]"} {
				if got := agents[i].record(); got != want {
					t.Errorf("VM %d's agent got %q, want %q", i, got, want)
				}
			}
			var ready []string
			for _, l := range r.remaining() {
				if strings.Contains(l, "] VM ") {
					ready = append(ready, l)
				}
			}
			vmLine := func(name string) string { return at + `VM ` + name + ` \(2 CPUs, 1024 MiB\) ready in \d+\.\d\ds\n$` }
			matchEach(t, "VM", ready, vmLine("build"), vmLine("db"))
			if _, err := execAll(t, c, &pluginv1alpha.ExecRequest{EnvironmentId: id, Command: []string{"true"}, Workdir: "/"}); err != nil {
				t.Errorf("Exec: %v", err)
			}
		})
	}
}

// Under container_command image, a job's container's image with neither an
// Entrypoint nor a Cmd, or whose command starts with an empty program name,
// fails Start with FailedPrecondition, naming it, before any VM boots;
// under none the same image starts.
func TestStartFailsOnACommandlessContainerImage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		desc string
		// cache returns a cache of each subtest's own: newTestServer
		// sets its directory.
		cache func() *fakeCache
		want  string
	}{
		{
			"no command", func() *fakeCache { return &fakeCache{commandless: map[string]bool{testImage: true}} },
			"image " + testImage + ": it has neither an Entrypoint nor a Cmd, so the job's container has no command to run",
		},
		{
			"an empty program name", func() *fakeCache { return &fakeCache{emptyProgram: map[string]bool{testImage: true}} },
			"image " + testImage + ": its command, its Entrypoint followed by its Cmd, starts with an empty program name",
		},
	} {
		for _, cc := range []config.ContainerCommand{config.ContainerCommandNone, config.ContainerCommandImage} {
			t.Run(tc.desc+"/"+cc.String(), func(t *testing.T) {
				t.Parallel()
				launcher := &fakeLauncher{}
				srv := newTestServer(t, tc.cache(), launcher)
				commandProfile(srv, cc)
				c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
				id := createOnCommandProfile(t, c)
				_, err := start(testContext(t), c, id)
				if cc == config.ContainerCommandNone {
					if err != nil {
						t.Errorf("Start = %v, want success: none runs no command", err)
					}
					return
				}
				if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != tc.want {
					t.Errorf("Start = %v; want FailedPrecondition: %s", err, tc.want)
				}
				if n := launcher.launched(); n != 0 {
					t.Errorf("%d job processes launched, want none", n)
				}
			})
		}
	}
}

// Under container_command image, the job's container's boot config carries
// its image's HEALTHCHECK as the image sets it, for the agent; under none
// it has no command, so no check either.
func TestContainerCommandCarriesTheImagesHealthcheck(t *testing.T) {
	t.Parallel()
	for _, cc := range []config.ContainerCommand{config.ContainerCommandNone, config.ContainerCommandImage} {
		t.Run(cc.String(), func(t *testing.T) {
			t.Parallel()
			agent := newHealthAgent()
			agent.set(&agentv1.HealthResponse{State: agentv1.HealthResponse_STATE_HEALTHY}, nil)
			cache := &fakeCache{healthchecks: map[string]*imagecache.Healthcheck{
				testImage: {Test: []string{"CMD", "test", "-S", "/run/daemon.sock"}, Interval: time.Second, Timeout: 3 * time.Second, StartInterval: 100 * time.Millisecond, Retries: 5},
			}}
			launcher := &fakeLauncher{vmAgents: map[int]agentv1.AgentServiceServer{0: agent}}
			srv := newTestServer(t, cache, launcher)
			commandProfile(srv, cc)
			c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
			id := createOnCommandProfile(t, c)
			if _, err := start(testContext(t), c, id); err != nil {
				t.Fatal(err)
			}
			got := specOf(t, launcher, id).GetVms()[0].GetBoot().GetService()
			if cc == config.ContainerCommandNone {
				if got != nil {
					t.Errorf("the job's container's boot config has a command under none: %v", got)
				}
				return
			}
			want := &agentv1.Healthcheck{
				Test: []string{"CMD", "test", "-S", "/run/daemon.sock"}, Interval: durationpb.New(time.Second),
				Timeout: durationpb.New(3 * time.Second), StartInterval: durationpb.New(100 * time.Millisecond), Retries: 5,
			}
			if !proto.Equal(got.GetHealthcheck(), want) {
				t.Errorf("the job's container's boot config's health check = %v, want %v", got.GetHealthcheck(), want)
			}
		})
	}
}

// A job's container whose command can't start fails Start with
// FailedPrecondition, naming its VM and quoting the agent, with its VM's
// output, which the plugin's log keeps: its command runs under no env of
// the workflow's.
func TestStartFailsWhenTheContainersCommandCannotStart(t *testing.T) {
	t.Parallel()
	agent := &recordingAgent{startErr: status.Error(codes.FailedPrecondition, "service entrypoint.sh: no such file or directory")}
	launcher := &fakeLauncher{vmAgents: map[int]agentv1.AgentServiceServer{0: agent}, bootOutput: true}
	srv := newTestServer(t, &fakeCache{}, launcher)
	buf := &logBuffer{}
	srv.log = slog.New(slog.NewTextHandler(buf, nil))
	commandProfile(srv, config.ContainerCommandImage)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	id := createOnCommandProfile(t, c)
	_, err := start(testContext(t), c, id)
	const summary = "VM build: its command did not start: service entrypoint.sh: no such file or directory"
	if want := summary + bootOutput; status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != want {
		t.Errorf("Start = %v; want FailedPrecondition: %q", err, want)
	}
	if !strings.Contains(buf.String(), "console line 25") {
		t.Errorf("the plugin's log lacks the job's container's output:\n%s", buf)
	}
	if got := agent.record(); got != "Ping StartService map[]" {
		t.Errorf("the job's container's agent got %q, want one StartService after its Ping", got)
	}
	if launcher.alive() != 0 {
		t.Error("a failed Start left its job process running")
	}
}

// startingContainer creates a job with no service on the cc profile under
// container_command image, whose job's container's agent is agent, and
// starts it in the background, once Start has said the VM is ready and
// that it waits for its health.
func startingContainer(t *testing.T, agent *healthAgent) (*runningStart, *logBuffer) {
	t.Helper()
	launcher := &fakeLauncher{vmAgents: map[int]agentv1.AgentServiceServer{0: agent}}
	srv := newTestServer(t, &fakeCache{}, launcher)
	buf := &logBuffer{}
	srv.log = slog.New(slog.NewTextHandler(buf, nil))
	commandProfile(srv, config.ContainerCommandImage)
	c := pluginv1alpha.NewBackendPluginClient(serve(t, srv))
	id := createOnCommandProfile(t, c)
	ctx, cancel := context.WithCancel(testContext(t))
	t.Cleanup(cancel)
	r := startInBackground(ctx, c, id)
	for _, want := range []string{
		at + `image ` + regexp.QuoteMeta(testImage) + ` ready `,
		at + `VM build \(2 CPUs, 1024 MiB\) ready in `,
		at + `waiting for VM build to be healthy\n$`,
	} {
		if l := r.next(t); !regexp.MustCompile(want).MatchString(l) {
			t.Fatalf("progress line %q, want one matching %s", l, want)
		}
	}
	return r, buf
}

// Start waits while the job's container's check is starting, naming its
// VM, and completes once it is healthy.
func TestStartWaitsForTheContainersHealth(t *testing.T) {
	t.Parallel()
	agent := newHealthAgent()
	r, buf := startingContainer(t, agent)
	waitFor(t, "a second Health call", func() bool { return agent.called() >= 2 })
	select {
	case err := <-r.done:
		t.Fatalf("Start returned %v while the job's container's check was starting", err)
	default:
	}
	agent.set(&agentv1.HealthResponse{State: agentv1.HealthResponse_STATE_HEALTHY}, nil)
	if err := r.result(t); err != nil {
		t.Fatal(err)
	}
	lines := r.remaining()
	if len(lines) != 2 || !regexp.MustCompile(at+`VM build healthy after \d+\.\d\ds\n$`).MatchString(lines[0]) ||
		!strings.Contains(lines[1], "] started in ") {
		t.Errorf("progress lines after the wait %q; want the VM's health, then the total", lines)
	}
	for _, want := range []string{`msg="waiting for the job's container's health" env=`, `msg="the job's container healthy" env=`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("the plugin's log lacks %q:\n%s", want, buf)
		}
	}
}

// A job's container whose check reports unhealthy fails Start with
// FailedPrecondition, naming its VM, with the check's output.
func TestStartFailsOnAnUnhealthyContainer(t *testing.T) {
	t.Parallel()
	agent := newHealthAgent()
	r, _ := startingContainer(t, agent)
	agent.set(&agentv1.HealthResponse{State: agentv1.HealthResponse_STATE_UNHEALTHY, Output: "not ready\r\n"}, nil)
	err := r.result(t)
	if want := "VM build is unhealthy\nlast health check:\nnot ready"; status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != want {
		t.Errorf("Start = %v; want FailedPrecondition: %q", err, want)
	}
	if slices.ContainsFunc(r.remaining(), func(l string) bool { return strings.Contains(l, "started in") }) {
		t.Error("the failed Start said it started")
	}
}

// stoppingAgent is the agent of a VM whose command has exited, flushing
// before it exits: it answers Ping, and refuses Exec, CopyIn and CopyOut
// with Unavailable, as the agent does then, after sending on entered.
type stoppingAgent struct {
	fakeAgent
	entered chan struct{}
}

func (a *stoppingAgent) refuse() error {
	a.entered <- struct{}{}
	return status.Error(codes.Unavailable, "the VM's command exited; the agent is stopping")
}

func (a *stoppingAgent) Exec(*agentv1.ExecRequest, agentv1.AgentService_ExecServer) error {
	return a.refuse()
}

func (a *stoppingAgent) CopyIn(agentv1.AgentService_CopyInServer) error { return a.refuse() }

func (a *stoppingAgent) CopyOut(*agentv1.CopyOutRequest, agentv1.AgentService_CopyOutServer) error {
	return a.refuse()
}

// An Exec, CopyIn or CopyOut that the job's container's agent refuses
// because the VM's command exited, while the agent still answers Ping as
// it flushes, fails as any call on a job whose container exited does: with
// FailedPrecondition, the VM's exit code and its console tail, once the
// job process reports the exit. Until then the call waits, and one whose
// VM is not reported exited within the lost agent grace fails naming the
// VM, never with the agent's Unavailable.
func TestCallRefusedAsTheContainersCommandExited(t *testing.T) {
	t.Parallel()
	dest := "/var/run/act/"
	calls := map[string]func(c pluginv1alpha.BackendPluginClient, id string) error{
		"Exec": func(c pluginv1alpha.BackendPluginClient, id string) error {
			_, err := execAll(t, c, &pluginv1alpha.ExecRequest{EnvironmentId: id, Command: []string{"true"}})
			return err
		},
		"CopyIn": func(c pluginv1alpha.BackendPluginClient, id string) error {
			return copyInAll(t, c, &pluginv1alpha.CopyInChunk{EnvironmentId: &id, DestPath: &dest, Data: []byte("ok")})
		},
		"CopyOut": func(c pluginv1alpha.BackendPluginClient, id string) error {
			_, err := copyOutAll(t, c, id, "/x")
			return err
		},
	}
	for name, call := range calls {
		t.Run(name+" then the exit", func(t *testing.T) {
			t.Parallel()
			agent := &stoppingAgent{entered: make(chan struct{}, 1)}
			launcher := &fakeLauncher{agent: agent}
			c, id := startedWith(t, launcher, time.Hour)
			done := make(chan error, 1)
			go func() { done <- call(c, id) }()
			within(t, agent.entered, name+" reaching the agent")
			launcher.report(t, id, &jobv1.Event{Event: &jobv1.Event_VmExited{VmExited: &jobv1.VMExited{
				ExitCode: 0, ConsoleTail: "daemon: idle, exiting\n",
			}}})
			wantGone(t, name, within(t, done, name), "VM job exited (0)\nconsole:\ndaemon: idle, exiting")
		})
		t.Run(name+" and no exit", func(t *testing.T) {
			t.Parallel()
			agent := &stoppingAgent{entered: make(chan struct{}, 1)}
			c, id := startedWith(t, &fakeLauncher{agent: agent}, 100*time.Millisecond)
			wantGone(t, name, call(c, id),
				"VM job: the connection to its agent broke, and the VM has not exited: the VM's command exited; the agent is stopping")
		})
	}
}
