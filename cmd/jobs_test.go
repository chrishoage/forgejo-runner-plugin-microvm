// SPDX-License-Identifier: GPL-3.0-or-later

//go:build kvm

package cmd_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/agent/v1"
	jobv1 "github.com/chrishoage/forgejo-runner-plugin-microvm/internal/gen/runnermicrovm/job/v1"
)

// jobsWorkspace is the GITHUB_WORKSPACE every job in the test has, as the
// runner gives every job of one repository the same one.
const jobsWorkspace = "/workspace/o/r"

// withReadWriteDisk gives VM i of spec the host file source as a read-write
// disk at target, in its job spec and in the boot config file of its boot
// root.
func withReadWriteDisk(t *testing.T, spec *jobv1.Spec, i int, source, target string) {
	t.Helper()
	v := spec.GetVms()[i]
	v.Disks = append(v.Disks, &jobv1.Disk{Source: source, BlockId: "disk0", ReadWrite: true})
	v.GetBoot().Disks = append(v.GetBoot().Disks, &agentv1.Disk{BlockId: "disk0", Target: target, ReadWrite: true})
	cfg, err := proto.Marshal(v.GetBoot())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.GetRootDir(), vmsAgentDir, "boot-config.binpb"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
}

// beginJobs begins each job id in VM 0, with the workspace parent
// /workspace, the act path /var/run/act/<id> and the temp directory
// /var/tmp/runner-<id>.
func (j *severalVMs) beginJobs(ctx context.Context, t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := j.agents[0].BeginJob(ctx, &agentv1.BeginJobRequest{
			JobId: id, ActPath: "/var/run/act/" + id, TempDir: "/var/tmp/runner-" + id, WorkdirParent: "/workspace",
		}); err != nil {
			t.Fatalf("BeginJob %s: %v", id, err)
		}
	}
}

// jobSh runs script with sh in VM 0 as job id, with jobsWorkspace as its
// GITHUB_WORKSPACE and the job's id as $1, and fails t unless it exits 0.
// It returns the output.
func (j *severalVMs) jobSh(ctx context.Context, t *testing.T, id, script string) string {
	t.Helper()
	code, out, err := j.execRequest(ctx, 0, &agentv1.ExecRequest{
		Argv: []string{"sh", "-c", script, "sh", id}, Env: map[string]string{"GITHUB_WORKSPACE": jobsWorkspace}, JobId: id,
	})
	if err != nil || code != 0 {
		t.Fatalf("job %s's script exited %d, %v:\n%s\nscript:\n%s", id, code, err, out, script)
	}
	return out
}

// sh runs script with sh in VM 0 as no job and fails t unless it exits 0.
func (j *severalVMs) sh(ctx context.Context, t *testing.T, script string) string {
	t.Helper()
	code, out, err := j.exec(ctx, 0, "sh", "-c", script)
	if err != nil || code != 0 {
		t.Fatalf("the script exited %d, %v:\n%s\nscript:\n%s", code, err, out, script)
	}
	return out
}

// copyOutFile returns the file p in VM 0 as job id sees it, through
// CopyOut.
func (j *severalVMs) copyOutFile(ctx context.Context, t *testing.T, id, p string) string {
	t.Helper()
	stream, err := j.agents[0].CopyOut(ctx, &agentv1.CopyOutRequest{Path: p, JobId: id})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("CopyOut %s as job %s: %v", p, id, err)
		}
		b.Write(chunk.GetChunk())
	}
	tr := tar.NewReader(&b)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatalf("CopyOut %s as job %s: no file in the archive", p, id)
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == filepath.Base(p) {
			body, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
	}
}

// alive is a shell function: whether the process $1 runs, a zombie not
// counted, since PID 1 reaps a killed orphan only after it died.
const alive = `alive() { [ -e "/proc/$1" ] && ! grep -q '^State:.*Z' "/proc/$1/status" 2>/dev/null; }
`

// Several jobs in one booted VM with a read-write ext4 disk, 512 MiB:
//   - two jobs, both with the GITHUB_WORKSPACE /workspace/o/r, each write a
//     file there and to /tmp, and each sees only its own, through Exec and
//     through CopyOut, while the VM's own workspace and /tmp hold neither;
//   - job A leaves a nohup sleep, a setsid sleep and a double-forked sleep
//     behind; ending A kills all three, while job B's sleep keeps running,
//     and deletes A's directories and cgroup, freezing nothing: B still
//     writes the disk;
//   - what A wrote to the disk survives a kill of the VM, with no flush,
//     right after ending A returned: a fresh VM booted on the disk reads it;
//   - in that VM, after a job's end, the VM's own flush, at its stop, still
//     leaves the disk clean.
func TestJobsInOneVM(t *testing.T) {
	t.Parallel()
	disk := ext4Disk(t, "jobs")
	spec := vmsSpec(t, "jobs")
	withReadWriteDisk(t, spec, 0, disk, "/data")
	j := launchVMs(t, spec)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	j.beginJobs(ctx, t, "job-a", "job-b")

	for _, id := range []string{"job-a", "job-b"} {
		j.jobSh(ctx, t, id, `mkdir -p "$GITHUB_WORKSPACE" && echo "$1" > "$GITHUB_WORKSPACE/own" && echo "$1" > /tmp/own`)
	}
	for _, id := range []string{"job-a", "job-b"} {
		if out := j.jobSh(ctx, t, id, `cat "$GITHUB_WORKSPACE/own" /tmp/own`); out != id+"\n"+id+"\n" {
			t.Errorf("job %s reads %q from its workspace and /tmp, want its own", id, out)
		}
		for _, p := range []string{jobsWorkspace + "/own", "/tmp/own"} {
			if got := j.copyOutFile(ctx, t, id, p); got != id+"\n" {
				t.Errorf("job %s's CopyOut of %s = %q, want its own", id, p, got)
			}
		}
	}
	j.sh(ctx, t, `test ! -e /workspace/o && test ! -e /tmp/own`)

	j.jobSh(ctx, t, "job-a", `echo durable-a > /data/from-a
nohup sleep 1001 >/dev/null 2>&1 &
echo $! > /root/pid-a-nohup
setsid sleep 1002 >/dev/null 2>&1 &
echo $! > /root/pid-a-setsid
(sleep 1003 >/dev/null 2>&1 & echo $! > /root/pid-a-double)
`)
	j.jobSh(ctx, t, "job-b", `nohup sleep 1004 >/dev/null 2>&1 &
echo $! > /root/pid-b`)
	j.sh(ctx, t, alive+`for f in /root/pid-*; do alive "$(cat "$f")" || { echo "$f is not running"; exit 1; }; done`)

	if err := j.agents[0].EndJob(ctx, "job-a"); err != nil {
		t.Fatalf("EndJob job-a: %v", err)
	}
	// Zombies are reaped by PID 1 a moment after the kill.
	j.sh(ctx, t, alive+`for f in /root/pid-a-*; do
  for i in $(seq 100); do alive "$(cat "$f")" || continue 2; sleep 0.05; done
  echo "$f still runs after job A ended"; exit 1
done
alive "$(cat /root/pid-b)" || { echo "job B's sleep was killed"; exit 1; }
for d in /var/run/act/job-a /var/tmp/runner-job-a /.runner-microvm/jobs/job-a /sys/fs/cgroup/runner-microvm/job-a; do
  test ! -e "$d" || { echo "$d is still there"; exit 1; }
done`)
	// A frozen disk would hang this write.
	j.jobSh(ctx, t, "job-b", `echo b > /data/from-b`)

	j.stop(t, 0)
	select {
	case <-j.proc.Exited:
	case <-time.After(vmsEventBound):
		t.Fatalf("the job process still runs %v after its VM was killed", vmsEventBound)
	}

	again := vmsSpec(t, "jobs-again")
	withReadWriteDisk(t, again, 0, disk, "/data")
	k := launchVMs(t, again)
	if out := k.sh(ctx, t, `cat /data/from-a`); strings.TrimSpace(out) != "durable-a" {
		t.Errorf("the fresh VM reads %q from job A's file, want durable-a", out)
	}
	k.beginJobs(ctx, t, "job-c")
	k.jobSh(ctx, t, "job-c", `echo c > /data/from-c`)
	if err := k.agents[0].EndJob(ctx, "job-c"); err != nil {
		t.Fatalf("EndJob job-c: %v", err)
	}
	if !needsRecovery(t, disk) {
		t.Error("the disk needs no recovery after a job's end, though the VM still has it mounted: was it frozen?")
	}
	if err := k.agents[0].Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if needsRecovery(t, disk) {
		t.Error("the disk needs recovery after the VM's flush: the flush did not leave it clean")
	}
}
