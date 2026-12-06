// SPDX-License-Identifier: GPL-3.0-or-later

package plugin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/admission"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/agentclient"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/config"
	pluginv1alpha "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/plugin/v1alpha"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/joblaunch"
	"github.com/chrishoage/forgejo-runner-plugin-microvm/internal/secret"
)

// Name is the plugin's name in Capabilities.
const Name = "runner-microvm"

// The job's paths and OS, as Create returns them (PROTO-7). They are fixed:
// nothing asks for them to change.
const (
	rootPath      = "/"
	actPath       = config.ActPath
	toolCachePath = config.ToolCachePath
	tempPath      = config.TempPath
	platformOS    = "Linux"
)

// defaultPath is the plugin's default PATH, which Create returns as the
// runner's default_path_variable: the runner uses it for a job whose image
// sets no PATH. Start puts it in the boot config as the agent's default
// PATH, so the runner and the agent use one value.
const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// runnerArch returns the runner's name (RUNNER_ARCH) for goarch, the host's
// architecture, or an error naming it when libkrun doesn't support it. Images
// resolve for the host's platform, so the job's arch is the host's.
func runnerArch(goarch string) (string, error) {
	switch goarch {
	case "amd64":
		return "X64", nil
	case "arm64":
		return "ARM64", nil
	}
	return "", fmt.Errorf("runner-microvm runs only on amd64 and arm64, the architectures libkrun supports, not on %q", goarch)
}

// Config is what the server needs from startup.
type Config struct {
	Dirs Dirs
	// LibDir holds libkrun and libkrunfw; empty loads them by soname.
	LibDir string
	// LibkrunLogLevel is libkrun's log level in every VM: warn, info,
	// debug or trace.
	LibkrunLogLevel string
	// LogLevel is the log level every job process, VM child and agent
	// follows, the plugin's own: debug, info, warn or error.
	LogLevel string
	// MaxMemoryMiB caps the memory of every running VM, across all jobs
	// (max_memory_mib); 0 means no cap (QUE-1).
	MaxMemoryMiB uint64
	// KeepJobLogs makes Remove move each job's job logs to
	// <state>/logs/<id>/ rather than delete them (LOG-3).
	KeepJobLogs bool
	// JobBinary is the extracted job binary's path.
	JobBinary string
	// MkfsExt4 is the host's mkfs.ext4, which formats each scratch disk.
	MkfsExt4 string
	// Agent is the agent's path in <state>/bin/, which each VM's boot
	// root hard-links.
	Agent string
	// Profiles are the config file's profiles, which Create picks from.
	Profiles config.Profiles
	// Cache and Launcher are the plugin's two seams.
	Cache    ImageCache
	Launcher JobLauncher
	// ReadyTimeout is how long Start waits for the agent to answer Ping.
	ReadyTimeout time.Duration
	// LostAgentGrace is how long a call whose agent failed, and is gone,
	// waits for the job process to report the VM exited (agentError).
	LostAgentGrace time.Duration
	// BackstopDelay is how long after its environment timeout the plugin
	// removes a job the runner has not (PROTO-14).
	BackstopDelay time.Duration
	// FlushTimeout is how long Remove waits for a VM's flush (STO-9).
	FlushTimeout time.Duration
	// Arch is the runner's name for the host's architecture (runnerArch),
	// which Create returns.
	Arch string
}

// Server is the runner's BackendPlugin service and the job table.
type Server struct {
	pluginv1alpha.UnimplementedBackendPluginServer

	log *slog.Logger
	cfg Config
	// runtime addresses the agent sockets under the runtime directory.
	runtime   *sockDir
	closeOnce sync.Once

	mu   sync.Mutex
	jobs map[string]*job
	// profiles are the profiles Create picks from; SetProfiles replaces
	// them.
	profiles config.Profiles
	// closed is set by Close: SetProfiles then does nothing.
	closed bool
	// draining is set by Drain: Create then fails with Unavailable.
	// removing counts the removals of jobs already out of the table and
	// still being torn down. drained closes once draining is set, the table
	// is empty and removing is 0, and done is set then.
	draining bool
	removing int
	drained  chan struct{}
	done     bool

	// health is the standard health service: SERVING for "" and the
	// BackendPlugin service until Drain, then NOT_SERVING.
	health *health.Server

	// shared are the shared VMs of each profile, by its name, in the order
	// they were made, from then until they have stopped: the first holds
	// the profile's turn, or will, and those after it wait for it to stop,
	// the last taking the jobs that arrive meanwhile (attach). Guarded by
	// mu. sharedVMs counts the shared VMs' owners still running, which
	// Close waits for.
	shared    map[string][]*sharedVM
	sharedVMs sync.WaitGroup

	// removals counts the removals in progress of jobs Remove or the
	// backstop took out of the table, which Close waits for: gRPC's Stop
	// doesn't wait for a Remove still tearing its job down.
	removals sync.WaitGroup

	// statDisk reads a disk's source for its queue's key: os.Stat, which
	// a test replaces with one that hangs, as on a dead mount.
	statDisk func(string) (fs.FileInfo, error)
	// statting holds each disk source with a stat in flight, which leaves
	// it when that stat returns, however long after its Start ended:
	// statMu guards it.
	statMu   sync.Mutex
	statting map[string]struct{}

	// admission is the memory budget and the disk queues, which each job
	// is admitted to at Start and released from once its job process group
	// is reaped (QUE-1, QUE-3, QUE-7).
	admission *admission.Admitter
	// drainCtx ends when the drain begins, with errShuttingDown as its
	// cause, ending every Start's wait for admission.
	drainCtx   context.Context
	startDrain context.CancelCauseFunc

	// warnedIgnored is set by the first Create that carries a request field
	// the plugin ignores, which logs the one warning naming them.
	warnedIgnored atomic.Bool

	// newID makes each environment id add tries: newID outside tests.
	newID func() (string, error)
}

// service is one of a job's services, as Create took it from the request.
type service struct {
	// key is the service's key in the workflow's services:, which messages
	// quote.
	key string
	// name is its VM's name on the job network: key by the Docker
	// backend's alias rule (serviceName).
	name string
	// hostname is its VM's kernel's hostname: name made a DNS label
	// (dnsName).
	hostname string
	// image is the image its VM runs.
	image string
	// env is the service's own environment, laid over its image's. It may
	// carry secrets, so it never shows in a log line or a host file: only
	// its VM's StartService reveals it.
	env secret.Env
}

// job is one job in the table, from Create to Remove.
type job struct {
	id    string
	image string
	// created is when Create added the job, which Remove's line measures
	// from.
	created time.Time
	// hostname is the job's container's name on the job network: the
	// runner's name for the job made DNS-safe (GST-12).
	hostname string
	// services are the workflow's services, in the order the runner lists
	// them: VM i+1 of the job runs services[i].
	services []service
	// profileName names the profile the job's label picked, and profile is
	// the job's copy of it, taken at Create: a later change of the config
	// never changes it (CFG-7).
	profileName string
	profile     config.Profile
	// label is the label argument the job was created with, which
	// messages quote.
	label string
	// actPath and tempDir are the act path and temp directory Create
	// returned: the fixed ones, or a job of its own's on a shared profile.
	actPath, tempDir string
	// backstop removes the job at its environment timeout plus the
	// backstop delay, if the runner has not (PROTO-14); nil when the
	// runner sent no timeout. It is set before the job enters the table.
	backstop *time.Timer

	// ctx is cancelled when Remove starts, so a call still unwinding on the
	// job ends at once (PROTO-13).
	ctx    context.Context
	cancel context.CancelFunc

	// ready is set once Start has booted the job's container, before Start
	// releases mu. Exec, CopyIn and CopyOut read it before they wait for mu,
	// so a call made while Start is still in progress fails at once with
	// FailedPrecondition (PROTO-11) instead of waiting out the pull and the
	// boot, and running once they succeed.
	ready atomic.Bool

	// mu is held by every call on the job for its whole length, so Remove
	// waits until a cancelled call has unwound before it tears the job down.
	// A call that holds it releases it promptly once ctx is cancelled, also
	// while it is blocked on the runner's stream (await), so Remove never
	// waits long. A call waits for it only as long as its own context runs
	// (lockJob). Everything below is guarded by it.
	mu jobLock
	// removed is set by Remove: a call that found the job just before
	// Remove took it out of the table sees it and fails with NotFound.
	removed bool
	// started is set when Start begins, and startErr when it failed: a
	// job is started once only, and never again after a failed Start.
	started  bool
	startErr error
	// proc is the job process, from Start's launch until teardown.
	proc *joblaunch.Process
	// agent is the job's container's agent, once it answered Ping.
	agent *agentclient.Client
	// gone is set when Start succeeds, and cancelled, with the
	// FailedPrecondition status every call on the job then fails with as
	// its cause, once the job's container's VM has died: the job process
	// reported it exited, or failed, or exited itself. watched closes once
	// the goroutine that watches for it has returned. They are set under
	// mu, and gone is cancelled without it.
	gone    context.Context
	watched chan struct{}
	// vm is the shared VM a job on a shared profile uses, from its Start's
	// attach until it detaches, at a failed Start or at Remove; agent is
	// then the VM's agent, and gone the VM's. begun is set from the moment
	// BeginJob is sent, which may begin the job in the VM even when its
	// reply is lost, until the job is ended there (EndJob).
	vm    *sharedVM
	begun bool
	// owner, set only on a shared VM's own job, is the VM it is.
	owner *sharedVM
}

// agentJob is the job id j's agent calls name: its own in a shared VM,
// none in a VM of its own.
func (j *job) agentJob() string {
	if j.vm != nil {
		return j.id
	}
	return ""
}

// NewServer returns a server with an empty job table. cfg.Dirs.Runtime must
// exist. Close releases it.
func NewServer(log *slog.Logger, cfg Config) (*Server, error) {
	if cfg.Arch == "" {
		return nil, errors.New("no arch for Create to return")
	}
	rt, err := openSockDir(cfg.Dirs.Runtime)
	if err != nil {
		return nil, err
	}
	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = agentclient.ReadyTimeout
	}
	if cfg.LostAgentGrace == 0 {
		cfg.LostAgentGrace = lostAgentGrace
	}
	if cfg.BackstopDelay == 0 {
		cfg.BackstopDelay = backstopDelay
	}
	if cfg.FlushTimeout == 0 {
		cfg.FlushTimeout = flushTimeout
	}
	hs := health.NewServer()
	hs.SetServingStatus("", healthv1.HealthCheckResponse_SERVING)
	hs.SetServingStatus(pluginv1alpha.BackendPlugin_ServiceDesc.ServiceName, healthv1.HealthCheckResponse_SERVING)
	drainCtx, startDrain := context.WithCancelCause(context.Background())
	return &Server{
		log: log, cfg: cfg, runtime: rt, jobs: map[string]*job{}, profiles: cfg.Profiles,
		drained: make(chan struct{}), health: hs, newID: newID, shared: map[string][]*sharedVM{},
		admission: admission.New(cfg.MaxMemoryMiB), drainCtx: drainCtx, startDrain: startDrain,
		statDisk: os.Stat, statting: map[string]struct{}{},
	}, nil
}

// errShuttingDown is Create's error during a drain. Unavailable is reserved
// for it: the runner reads it as "the plugin is gone".
var errShuttingDown = status.Error(codes.Unavailable, "runner-microvm is shutting down")

// Drain starts the drain: health turns NOT_SERVING, and every later Create
// fails with Unavailable, as does every Start still waiting for admission or
// that would begin waiting, while every job already created is served as
// usual until it is removed. Drained closes once no job is left. A second
// Drain does nothing more.
func (s *Server) Drain() {
	s.mu.Lock()
	first := !s.draining
	s.draining = true
	s.checkDrained()
	s.mu.Unlock()
	s.startDrain(errShuttingDown)
	if first {
		// Every status it has turns NOT_SERVING, and stays so.
		s.health.Shutdown()
	}
}

// Drained closes once a drain has begun and no job is left: the table is
// empty and every removal has finished.
func (s *Server) Drained() <-chan struct{} { return s.drained }

// checkDrained closes drained once a drain has begun and no job is left.
// s.mu is held.
func (s *Server) checkDrained() {
	if s.draining && !s.done && len(s.jobs) == 0 && s.removing == 0 {
		s.done = true
		close(s.drained)
	}
}

// take takes the job id out of the table for its removal, and counts the
// removal until its finish is called. It reports false when the table has
// no such job.
func (s *Server) take(id string) (*job, func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, nil, false
	}
	return j, s.takeLocked(id), true
}

// takeLocked takes the job id, which is in the table, out of it, and counts
// its removal until the returned func is called. s.mu is held.
func (s *Server) takeLocked(id string) func() {
	delete(s.jobs, id)
	s.removing++
	s.removals.Add(1)
	return func() {
		defer s.removals.Done()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.removing--
		s.checkDrained()
	}
}

// SetProfiles replaces the profiles later Creates pick from. A job already
// created keeps its own copy of its profile (CFG-7). ps must not change
// afterwards. Once s is closed it does nothing, and reports false: a reload
// still reading as the plugin stops finishes after Close.
func (s *Server) SetProfiles(ps config.Profiles) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.profiles = ps
	return true
}

// Close tears down every job still in the table, all at once, each as
// Remove does, waits for every removal already begun, and releases the
// server: one VM whose flush hangs costs its own flush timeout, not every
// other job's. A second Close does nothing more.
func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	jobs := s.jobs
	s.jobs = map[string]*job{}
	s.closed = true
	s.mu.Unlock()
	errs := make([]error, 0, len(jobs)+1)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Go(func() {
			err := s.remove(ctx, j)
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		})
	}
	wg.Wait()
	// A Remove or a backstop that took its job out of the table before
	// Close did may still be removing it: the plugin stops only once it
	// has, so its flush is not cut short.
	s.removals.Wait()
	// Every shared VM stops, flushed, once its last job is removed, and one
	// that died is torn down by its owner: wait for both.
	s.sharedVMs.Wait()
	s.closeOnce.Do(func() { errs = append(errs, s.runtime.Close()) })
	return errors.Join(errs...)
}

// Capabilities names the plugin.
func (s *Server) Capabilities(context.Context, *pluginv1alpha.CapabilitiesRequest) (*pluginv1alpha.CapabilitiesResponse, error) {
	return &pluginv1alpha.CapabilitiesResponse{Name: Name}, nil
}

// Create picks the job's image and profile from the label argument and
// returns the job's environment id, paths and platform. It boots nothing and
// waits for nothing: a job waits for admission at Start (PROTO-3). A job
// that needs more than the memory budget on its own fails with
// FailedPrecondition, since it could never be admitted (QUE-1). The job
// keeps a copy of its profile for its whole life.
func (s *Server) Create(ctx context.Context, req *pluginv1alpha.CreateRequest) (*pluginv1alpha.CreateResponse, error) {
	// During a drain nothing else about the request matters; add checks
	// again, under the table's lock, for a drain that begins meanwhile.
	if s.isDraining() {
		return nil, errShuttingDown
	}
	// The warning names the job once there is one; a Create refused
	// before that warns without it.
	var env string
	defer func() { s.warnIgnored(req, env) }()
	l, err := parseLabel(req.GetLabelArg())
	if err != nil {
		return nil, err
	}
	prof, err := s.lookupProfile(l.profile, req.GetLabelArg())
	if err != nil {
		return nil, err
	}
	image := req.GetImage()
	if image == "" {
		image = l.image
	}
	if image == "" {
		return nil, status.Error(codes.InvalidArgument, "no image: neither the label nor the job's container: names one")
	}
	hostname := dnsName(req.GetName())
	if prof.Shared() {
		if err := sharedRefusal(req.GetLabelArg(), l.profile, l.image, req.GetImage(), len(req.GetServices())); err != nil {
			return nil, err
		}
		// Every job in the shared VM has the VM's hostname (GST-12's
		// exception): one address, one /etc/hosts.
		hostname = dnsName(l.profile)
	}
	services, err := jobServices(req.GetName(), hostname, req.GetServices())
	if err != nil {
		return nil, err
	}
	// The request is well formed; only the operator can make room for it.
	if need := jobMemoryMiB(prof, services); !s.admission.Fits(need) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"the job needs %d MiB of memory, more than max_memory_mib, %d MiB: it could never run", need, s.admission.Cap())
	}
	// A missing or zero timeout sets no backstop.
	timeout := req.GetEnvironmentTimeout().AsDuration()
	// The backstop outlives Create, and its removal is never cancelled.
	j, err := s.add(context.WithoutCancel(ctx), image, hostname, services, req.GetLabelArg(), l.profile, prof, timeout)
	if err != nil {
		return nil, err
	}
	env = j.id
	s.log.Info("created", "env", j.id, "name", req.GetName(), "label", req.GetLabelArg(), "hostname", j.hostname, "image", image,
		"services", servicesAttr(services), "profile", j.profileName,
		"environment_timeout", timeout,
		"cpus", j.profile.CPUs, "memory_mib", j.profile.MemoryMiB, "scratch_gib", j.profile.ScratchGiB,
		"scratch_paths", j.profile.ScratchPaths, "mounts", mountsAttr(j.profile.Mounts), "disks", disksAttr(j.profile.Disks), "force_pull", j.profile.ForcePull, "container_command", j.profile.ContainerCommand.String(),
		"isolation", j.profile.Isolation.String(), "workdir_parent", j.profile.WorkdirParent, "act_path", j.actPath, "temp_dir", j.tempDir)
	return &pluginv1alpha.CreateResponse{
		EnvironmentId:       j.id,
		RootPath:            rootPath,
		ActPath:             j.actPath,
		ToolCachePath:       toolCachePath,
		TempPath:            j.tempDir,
		DefaultPathVariable: proto.String(defaultPath),
		Os:                  platformOS,
		Arch:                s.cfg.Arch,
	}, nil
}

// maxServices is the most services a job may have: the job network
// addresses maxVMs VMs, the job's container being one.
const maxServices = maxVMs - 1

// jobServices returns the services of a job whose runner's name is jobName,
// its container's hostname hostname, each named by the Docker backend's
// alias rule (serviceName), its hostname that name made a DNS label, in the
// order the runner lists them. More than maxServices fail with
// FailedPrecondition: the request is well formed, but no setting can make
// it run. A service with no name or no image fails with InvalidArgument:
// the runner skips a service whose image is empty, so one reaching the
// plugin is malformed. So do two VMs of the job with one name, the job's
// container's hostname included, and a VM's hostname that is another VM's
// name or hostname, naming both: one name in /etc/hosts can't reach two
// VMs, and a VM's own hostname must resolve to it.
func jobServices(jobName, hostname string, reqs []*pluginv1alpha.ServiceContainer) ([]service, error) {
	if len(reqs) > maxServices {
		return nil, status.Errorf(codes.FailedPrecondition,
			"the job has %d services, more than the %d a job network holds beside the job's container", len(reqs), maxServices)
	}
	// Each name and hostname taken, by the VM that has it; the job's
	// container's name is its hostname.
	taken := map[string]vmClaim{hostname: {kind: "name"}}
	claim := func(value string, c vmClaim) error {
		other, ok := taken[value]
		if !ok {
			taken[value] = c
			return nil
		}
		switch {
		case other.kind == c.kind && other.key == nil:
			return status.Errorf(codes.InvalidArgument,
				"service %q and the job's container (job %q) both have the %s %q on the job network", *c.key, jobName, c.kind, value)
		case other.kind == c.kind:
			return status.Errorf(codes.InvalidArgument,
				"services %q and %q both have the %s %q on the job network", *other.key, *c.key, c.kind, value)
		}
		h, n := c, other
		if h.kind != "hostname" {
			h, n = other, c
		}
		owner := "the job's container (job " + strconv.Quote(jobName) + ")"
		if n.key != nil {
			owner = "service " + strconv.Quote(*n.key)
		}
		return status.Errorf(codes.InvalidArgument, "service %q's hostname is %q, the name of %s on the job network", *h.key, value, owner)
	}
	out := make([]service, 0, len(reqs))
	for _, r := range reqs {
		key := r.GetName()
		if key == "" {
			return nil, status.Errorf(codes.InvalidArgument, "a service has no name (its image is %q)", r.GetImage())
		}
		if r.GetImage() == "" {
			return nil, status.Errorf(codes.InvalidArgument, "service %q has no image", key)
		}
		name := serviceName(key)
		if err := claim(name, vmClaim{key: &key, kind: "name"}); err != nil {
			return nil, err
		}
		host := dnsName(name)
		if host != name {
			if err := claim(host, vmClaim{key: &key, kind: "hostname"}); err != nil {
				return nil, err
			}
		}
		out = append(out, service{key: key, name: name, hostname: host, image: r.GetImage(), env: secret.EnvOf(r.GetEnv())})
	}
	return out, nil
}

// vmClaim is a VM's claim on a name on the job network: as its name or as
// its hostname, by the workflow key of its service, nil for the job's
// container.
type vmClaim struct {
	key  *string
	kind string
}

// servicesAttr formats a job's services for a log line, as name=image,
// comma-separated: never their environment, which may carry secrets.
func servicesAttr(svcs []service) string {
	parts := make([]string, len(svcs))
	for i, svc := range svcs {
		parts[i] = svc.name + "=" + svc.image
	}
	return strings.Join(parts, ",")
}

// warnIgnored logs one warning, at the first Create that carries any of
// them, naming the request fields req carries that the plugin ignores:
// backend_options (the runner's per-label options, which the config file
// covers), cap_add and cap_drop (set only by forgejo-runner exec; steps run
// as root with every capability, in a VM of their own), and a service's
// ports (services are reached by name only, by design). env is the job's
// environment id, or empty when the Create failed before it had one.
func (s *Server) warnIgnored(req *pluginv1alpha.CreateRequest, env string) {
	var fields []string
	if len(req.GetBackendOptions()) > 0 {
		fields = append(fields, "backend_options")
	}
	if len(req.GetCapAdd()) > 0 {
		fields = append(fields, "cap_add")
	}
	if len(req.GetCapDrop()) > 0 {
		fields = append(fields, "cap_drop")
	}
	if slices.ContainsFunc(req.GetServices(), func(svc *pluginv1alpha.ServiceContainer) bool { return len(svc.GetPorts()) > 0 }) {
		fields = append(fields, "ports")
	}
	if len(fields) == 0 || !s.warnedIgnored.CompareAndSwap(false, true) {
		return
	}
	attrs := []any{"name", req.GetName(), "fields", strings.Join(fields, ",")}
	if env != "" {
		attrs = append([]any{"env", env}, attrs...)
	}
	s.log.Warn("runner-microvm ignores these Create request fields; this warning is logged once", attrs...)
}

// jobCount returns how many jobs are in the table.
func (s *Server) jobCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jobs)
}

// isDraining reports whether a drain has begun.
func (s *Server) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

// jobMemoryMiB is the need from the memory budget of a job on profile p
// with services: the sum of memory_mib over its VMs, each of which, the
// job's container and every service, has the profile's.
func jobMemoryMiB(p config.Profile, services []service) uint64 {
	need := uint64(p.MemoryMiB)
	for range services {
		need += uint64(p.MemoryMiB)
	}
	return need
}

// lookupProfile returns a copy of the profile name names, or fails with
// InvalidArgument naming arg, the label argument, when there is none
// (CFG-6).
func (s *Server) lookupProfile(name, arg string) (config.Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prof, ok := s.profiles.Lookup(name)
	if !ok {
		return config.Profile{}, labelError(arg, "unknown profile %q", name)
	}
	// The job's own copy shares nothing with the profiles a reload swaps.
	prof.ScratchPaths = slices.Clone(prof.ScratchPaths)
	prof.Mounts = slices.Clone(prof.Mounts)
	prof.Disks = slices.Clone(prof.Disks)
	return prof, nil
}

// add puts a new job in the table, under a fresh environment id, with its
// image, its hostname, its services and its copy of the profile name names, and, for a
// timeout above 0, its backstop, which removes it with ctx. During a drain
// it fails with Unavailable, so no job enters the table once the drain has
// begun.
func (s *Server) add(ctx context.Context, image, hostname string, services []service, label, name string, prof config.Profile, timeout time.Duration) (*job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return nil, errShuttingDown
	}
	for {
		id, err := s.newID()
		if err != nil {
			return nil, status.Errorf(codes.Internal, "new environment id: %v", err)
		}
		if _, taken := s.jobs[id]; taken || s.hasKeptLogs(id) {
			continue
		}
		jobCtx, cancel := context.WithCancel(context.Background())
		j := &job{
			id: id, image: image, created: time.Now(), hostname: hostname, services: services, profileName: name, profile: prof,
			label: label, actPath: actPath, tempDir: tempPath, ctx: jobCtx, cancel: cancel, mu: newJobLock(),
		}
		if prof.Shared() {
			// The VM holds several jobs: each has an act path and a temp
			// directory of its own.
			j.actPath, j.tempDir = sharedActPath(id), sharedTempDir(id)
		}
		if timeout > 0 {
			// It runs only once add has released s.mu.
			j.backstop = time.AfterFunc(saturatingAdd(timeout, s.cfg.BackstopDelay), func() { s.removeForgotten(ctx, j, timeout) })
		}
		s.jobs[id] = j
		return j, nil
	}
}

// hasKeptLogs reports whether, with keep_job_logs set, an earlier job's kept
// logs are at <state>/logs/<id>. Kept logs outlive restarts, which the job
// table doesn't, so an id is fresh only if it names none: a job under such
// an id would lose its own logs at Remove, whose move never replaces them.
// Only a path that is there counts; any other error is left to that move,
// which warns.
func (s *Server) hasKeptLogs(id string) bool {
	if !s.cfg.KeepJobLogs {
		return false
	}
	_, err := os.Lstat(filepath.Join(s.cfg.Dirs.State, "logs", id))
	return err == nil
}

// saturatingAdd returns a+b, both at least 0, or the largest Duration where
// the sum overflows: a huge environment timeout must not wrap to a
// negative one, whose backstop fires at once.
func saturatingAdd(a, b time.Duration) time.Duration {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// newID returns an environment id: a short prefix and 8 random hex digits.
// The plugin chooses it, so it is safe as a path component.
func newID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "job-" + hex.EncodeToString(b), nil
}

func notFound(id string) error {
	return status.Errorf(codes.NotFound, "no environment %q", id)
}

// jobLock is a job's lock: a mutex whose wait a context can end, so a call
// queued behind another on the same job never outlives its own context.
type jobLock struct{ held chan struct{} }

func newJobLock() jobLock { return jobLock{held: make(chan struct{}, 1)} }

// Lock waits for l. Only Remove uses it, which cancels every call on the
// job first, so the wait is short.
func (l jobLock) Lock() { l.held <- struct{}{} }

// LockContext waits for l until ctx ends, and returns ctx's error then,
// without l.
func (l jobLock) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l jobLock) Unlock() {
	select {
	case <-l.held:
	default:
		panic("unlock of an unlocked job lock")
	}
}

// lookup returns the job id names, or NotFound.
func (s *Server) lookup(id string) (*job, error) {
	s.mu.Lock()
	j, ok := s.jobs[id]
	s.mu.Unlock()
	if !ok {
		return nil, notFound(id)
	}
	return j, nil
}

// lockJob locks j, waiting at most as long as ctx, the call's context,
// runs: it fails with ctx's status then, and with NotFound once Remove has
// had j. The caller unlocks it.
func (s *Server) lockJob(ctx context.Context, j *job) error {
	if err := j.mu.LockContext(ctx); err != nil {
		return status.FromContextError(err).Err()
	}
	if j.removed {
		j.mu.Unlock()
		return notFound(j.id)
	}
	return nil
}

// callContext returns ctx, also cancelled when Remove starts on j, and,
// once j is started, when its VM dies, with the status it died with as the
// cause (callError).
func callContext(ctx context.Context, j *job) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stopRemoved := context.AfterFunc(j.ctx, func() { cancel(context.Canceled) })
	stopGone := func() bool { return true }
	if gone := j.gone; gone != nil {
		stopGone = context.AfterFunc(gone, func() { cancel(context.Cause(gone)) })
	}
	return ctx, func() { stopRemoved(); stopGone(); cancel(context.Canceled) }
}

// callError is the status a call on j returns for err, its outcome, once
// ctx, its call context, has ended: Canceled when Remove ended it, the
// status the VM died with when its death did, else ctx's own code. While
// ctx runs, and for a call that succeeded, it is err.
func callError(ctx context.Context, j *job, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	if j.ctx.Err() != nil {
		return status.FromContextError(context.Canceled).Err()
	}
	if cause := context.Cause(ctx); status.Code(cause) == codes.FailedPrecondition {
		return cause
	}
	return status.FromContextError(ctx.Err()).Err()
}

// await runs op, a call on the runner's stream, and returns its error, or
// ctx's status as soon as ctx ends while op still blocks. A call holding the
// job then releases it at once when Remove cancels it, even while the runner
// neither reads nor writes. The call must return at once after a ctx error:
// op is still running then, and ends when gRPC cancels the stream, as the
// handler returns.
func await(ctx context.Context, op func() error) error {
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	}
}

// Remove takes the job out of the table and tears it down. It cancels any
// call still unwinding on the job first, and waits for it (PROTO-13).
//
// Once the job is out of the table, its teardown is the server's, not the
// call's: it runs to its end whatever becomes of ctx, so a Remove whose
// call the plugin's stop cancels still flushes its VM (STO-9), and Close
// waits for it. The call returns at once when ctx ends, with ctx's status,
// and otherwise with the teardown's outcome.
func (s *Server) Remove(ctx context.Context, req *pluginv1alpha.RemoveRequest) (*pluginv1alpha.RemoveResponse, error) {
	id := req.GetEnvironmentId()
	j, finish, ok := s.take(id)
	if !ok {
		return nil, notFound(id)
	}
	done := make(chan error, 1)
	go func() {
		defer finish()
		// The teardown is bounded by the flush timeout and the kill.
		done <- s.remove(context.WithoutCancel(ctx), j)
	}()
	select {
	case err := <-done:
		if err != nil {
			return nil, status.Errorf(codes.Internal, "remove %s: %v", id, err)
		}
		return &pluginv1alpha.RemoveResponse{}, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// backstopDelay is how long after a job's environment timeout the plugin
// removes it if the runner has not: long enough to leave the runner its own
// Remove first (PROTO-14).
const backstopDelay = 30 * time.Second

// removeForgotten is the backstop: it removes j with ctx, which the runner
// has not removed by its environment timeout plus the backstop delay,
// exactly as Remove does, and logs that the backstop fired (PROTO-14). A
// Remove after it gets NotFound, as for any unknown id.
func (s *Server) removeForgotten(ctx context.Context, j *job, timeout time.Duration) {
	s.mu.Lock()
	if s.jobs[j.id] != j {
		// Remove, or Close, has it.
		s.mu.Unlock()
		return
	}
	finish := s.takeLocked(j.id)
	s.mu.Unlock()
	defer finish()
	s.log.Warn("the runner has not removed the job within its environment timeout: removing it",
		"env", j.id, "environment_timeout", timeout, "backstop_delay", s.cfg.BackstopDelay)
	_ = s.remove(ctx, j)
}

// flushTimeout is how long Remove waits for a VM's flush: ample for a sync
// and a freeze (STO-9).
const flushTimeout = 30 * time.Second

// remove tears down j, which is out of the table: it stops its backstop,
// flushes its VM, ends the job process, which ends the VM, keeps the job's
// job logs when the operator asked to, and deletes the job's files. Every
// removal comes here, the runner's Remove, the backstop's and Close's, so
// logs are kept whatever removed the job.
func (s *Server) remove(ctx context.Context, j *job) error {
	if j.backstop != nil {
		j.backstop.Stop()
	}
	j.cancel()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.removed = true
	if j.vm != nil {
		// Its VM is the shared VM's: the job's end there kills its
		// processes and writes its writes through to the host.
		s.endJob(ctx, j)
	} else {
		s.flush(ctx, j)
	}
	// The kill can't be left half done: it returns once the group is
	// reaped, moments after SIGKILL. Only then is the guest's memory free;
	// a kill that fails leaves the VM perhaps running, so the job keeps
	// its memory, for good: nothing removes it again.
	reaped, err := s.stop(context.WithoutCancel(ctx), j)
	if reaped {
		s.release(j)
	}
	// When j was its shared VM's last job, the VM stops, flushed, as any
	// job's VM is at Remove; Remove returns once it has.
	vmStopped := s.detach(j)
	kept := s.keepJobLogs(ctx, j.id)
	err = errors.Join(err,
		s.cfg.Cache.Release(context.WithoutCancel(ctx), j.id),
		removeTree(s.jobStateDir(j.id)),
		removeTree(filepath.Join(s.cfg.Dirs.Runtime, j.id)),
	)
	if vmStopped != nil {
		<-vmStopped
	}
	level := slog.LevelInfo
	if err != nil {
		// The job ends either way: a teardown that failed costs it
		// nothing more, but may leave its files behind.
		level = slog.LevelWarn
	}
	attrs := []any{"env", j.id, "err", err, "since_create", time.Since(j.created).Round(time.Millisecond)}
	if kept != "" {
		attrs = append(attrs, "kept_logs", kept)
	}
	s.log.Log(ctx, level, "removed", attrs...)
	return err
}

// keepJobLogs moves the job logs of the job id to <state>/logs/<id>/ when
// keep_job_logs is set, and returns that directory, or "" when none were
// kept. A move that fails is a warning, and the job's logs are then deleted
// with its state directory: logs are worth keeping, not worth failing a
// Remove for.
func (s *Server) keepJobLogs(ctx context.Context, id string) string {
	if !s.cfg.KeepJobLogs {
		return ""
	}
	kept, err := keepJobLogs(s.cfg.Dirs.State, id, renameNoReplace)
	if err != nil {
		s.log.WarnContext(ctx, "could not keep the job's logs: deleting them", "env", id, "err", err)
	}
	return kept
}

// flush flushes the VM of j, which is locked, before Remove kills it, so the
// next job on its read-write mounts and disks sees what it wrote, and finds
// each disk clean (STO-9). Only a started job whose VM has read-write
// storage and has not died is flushed: a VM with nothing to keep is
// removed as fast as before, a failed Start kills its VM at once, and a
// dead VM's agent can't answer. The flush has flushTimeout, and ends at
// once when the VM dies meanwhile, or when ctx ends, which Remove's,
// the backstop's and Close's removals never cancel. A flush that fails is
// logged, naming the job, and Remove carries on: the runner can do nothing
// with a failed Remove, and the job is ending either way.
func (s *Server) flush(ctx context.Context, j *job) {
	if !j.ready.Load() || j.agent == nil || !readWriteStorage(j.profile) || j.gone.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.FlushTimeout)
	defer cancel()
	stop := context.AfterFunc(j.gone, cancel) //nolint:contextcheck // j.gone only cancels the flush's own context, derived from ctx
	defer stop()
	begin := time.Now()
	if err := j.agent.Flush(ctx); err != nil {
		s.log.Warn("the VM's flush failed: its last writes to read-write storage may be lost", "env", j.id, "err", err)
		return
	}
	s.log.Info("flushed", "env", j.id, "took", time.Since(begin).Round(time.Millisecond))
}

// readWriteStorage reports whether p gives its VM a read-write mount or
// disk.
func readWriteStorage(p config.Profile) bool {
	return slices.ContainsFunc(p.Mounts, func(m config.Mount) bool { return m.ReadWrite }) ||
		slices.ContainsFunc(p.Disks, func(d config.Disk) bool { return d.ReadWrite })
}

// stop closes j's agent connection and kills its job process, if any, and
// waits until its process group is reaped and its watcher has returned.
// It reports whether the group is reaped: a kill that fails keeps the job
// process, so the job's next teardown kills it again. j.mu is held.
func (s *Server) stop(ctx context.Context, j *job) (reaped bool, err error) {
	if j.agent != nil {
		// A shared VM's agent is the VM's, which closes it at its stop.
		if j.vm == nil {
			err = j.agent.Close()
		}
		j.agent = nil
	}
	if j.proc != nil {
		if killErr := s.cfg.Launcher.Kill(ctx, j.proc); killErr != nil {
			return false, errors.Join(err, killErr)
		}
		j.proc = nil
		if j.watched != nil {
			// The job process is gone, so its events end, and the
			// watcher with them.
			<-j.watched
			j.watched = nil
		}
	}
	return true, err
}

// release gives back j's admission. A shared VM's no longer holds its
// profile's turn then, recorded in the same step under s.mu, so no job
// arriving meanwhile takes the VM, now only tearing down, for the one it
// waits for (sharedWait).
func (s *Server) release(j *job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admission.Release(j.id)
	if vm := j.owner; vm != nil {
		vm.admitted = false
	}
}

func (s *Server) jobStateDir(id string) string {
	return filepath.Join(s.cfg.Dirs.State, "jobs", id)
}
