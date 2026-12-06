// SPDX-License-Identifier: GPL-3.0-or-later

//go:build kvm

package cmd_test

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// Through forgejo-runner's own job executor, on a shared profile with a
// read-write disk, one VM of 1 CPU and 512 MiB at a time:
//   - the shared profile's workflows in e2e/workflows/, run at once, meet in
//     one VM, each seeing only its own files, and the end of one kills its
//     leftover process while the other runs on;
//   - two jobs of one workflow, run at once in one VM, each write a file to
//     the disk with no sync of their own, and wait for the other's; once both are removed the VM has
//     stopped, flushed, and a job on a later boot of a fresh VM reads both;
//   - the image's command, which container_command: image starts at the
//     VM's boot, exiting stops the VM, and fails the job in it with the
//     VM's exit.
func TestSharedProfile(t *testing.T) {
	t.Parallel()
	disk := ext4Disk(t, "shared")
	p := startPluginWith(t, buildPlugin(t), "profiles:\n"+sharedProfileKeys("    disks:\n      - source: "+disk+"\n        target: /var/lib/state\n        read_write: true\n"))
	labels := map[string]string{sharedLabel: sharedImage(t) + ";profile=" + sharedProfile}

	files, err := filepath.Glob(filepath.Join(workflows, "shared-*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	wantSharedRun(t, runAtOnce(t, p, files, labels))

	// Each waits for the other's file before it ends, so neither finishes
	// before the other has attached: they run at once, in one VM.
	write := func(job, other string) string {
		return sharedStep(job, `echo "shared VM: $(cat /vm-marker)"
cat /vm-marker > /var/lib/state/`+job+`
i=0
until [ -e /var/lib/state/`+other+` ]; do
  i=$((i + 1)); [ "$i" -lt 1200 ] || { echo "`+other+` never ran beside this job"; exit 1; }
  sleep 0.1
done`)
	}
	log, err := runWorkflowOn(t, p, writeWorkflow(t, write("first", "second")+write("second", "first")), labels)
	if err != nil {
		t.Fatalf("the jobs writing to the disk failed: %v", err)
	}
	var written []string
	for _, m := range sharedVMLine.FindAllStringSubmatch(log, -1) {
		if !slices.Contains(written, m[1]) {
			written = append(written, m[1])
		}
	}
	if len(written) != 1 || strings.Count(log, "shared VM: vm-marker:") != 2 {
		t.Fatalf("the two jobs writing to the disk did not run in one VM: %q", written)
	}
	log, err = runWorkflowOn(t, p, writeWorkflow(t, sharedStep("later", `echo "later boot: $(cat /vm-marker)"
echo "first wrote: $(cat /var/lib/state/first)"
echo "second wrote: $(cat /var/lib/state/second)"`)), labels)
	if err != nil {
		t.Fatalf("the job on a later boot failed: %v", err)
	}
	m := regexp.MustCompile(`later boot: (vm-marker:\S+)`).FindStringSubmatch(log)
	if m == nil || m[1] == written[0] {
		t.Errorf("the later job ran in the first jobs' VM, %s, not a fresh one: %v", written[0], m)
	}
	for _, job := range []string{"first", "second"} {
		if !strings.Contains(log, job+" wrote: "+written[0]) {
			t.Errorf("the later job did not read what %s wrote, %s, from the disk", job, written[0])
		}
	}

	log, err = runWorkflowOn(t, p, writeWorkflow(t, sharedStep("exits", `pkill -f 'sleep 86400'`, "sleep 30")), labels)
	if err == nil {
		t.Fatal("the job whose VM's command exited succeeded")
	}
	if !regexp.MustCompile(`VM ` + sharedProfile + ` exited \(\d+\)`).MatchString(log) {
		t.Errorf("the job log does not show the shared VM's exit")
	}
}

// sharedStep is one job on the shared label, named job, whose steps run each
// script in turn, with `sh -e`.
func sharedStep(job string, scripts ...string) string {
	var b strings.Builder
	b.WriteString("  " + job + ":\n    runs-on: " + sharedLabel + "\n    steps:\n")
	for _, s := range scripts {
		b.WriteString("      - shell: sh -e {0}\n        run: |\n          " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n          ") + "\n")
	}
	return b.String()
}

// A shared VM with a read-write disk serves a stream of jobs, each started
// while the one before it still runs, and a job on a per-job profile
// wanting the disk arrives in the middle: it waits for the VM, whose
// holder line names it, and the shared job arriving after it waits behind
// it, saying why, instead of attaching. The VM stays up through the first
// job's Remove, the second writing in it after. Once the jobs ahead of it
// are removed the VM stops, flushed, and the per-job job gets the disk and
// reads what they wrote, with no sync of their own; once it is removed,
// the shared job behind it boots a fresh VM and reads what it wrote. One
// VM of 1 CPU and 512 MiB runs at a time.
func TestSharedVMWaitsFairly(t *testing.T) {
	t.Parallel()
	img, host := baseImage(t)
	disk := ext4Disk(t, "fair")
	p := startPluginWith(t, buildPlugin(t), fmt.Sprintf(`profiles:
  shared:
    cpus: 1
    memory_mib: 512
    isolation: none
    disks: [{source: %[1]s, target: /data, read_write: true}]
  rw:
    cpus: 1
    memory_mib: 512
    disks: [{source: %[1]s, target: /data, read_write: true}]
`, disk))
	ref := pushImage(t, host, "shared-fair-wait", img)
	shared := ref + ";profile=shared"
	quoted := regexp.QuoteMeta(disk)
	write := func(v *vm, name string) {
		t.Helper()
		if code, out := as(t, v, "0", "echo from-"+name+" > /data/"+name); code != 0 {
			t.Fatalf("%s's step exited %d:\n%s", name, code, out)
		}
	}

	first := bootImage(t, p, "first", shared)
	write(first, "first")
	second := bootImage(t, p, "second", shared)
	if !p.logMatches(regexp.MustCompile(`msg=started .*\benv=` + second.id + ` .*\bshared_vm=`)) {
		t.Fatal("the second job did not attach to the running shared VM")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	perJob := createImage(t, p, "per-job", ref+";profile=rw")
	perJobDone := perJob.startInBackground(ctx)
	waitForLog(t, p, `msg="waiting for disk" .*\benv=`+perJob.id+` disk=`+quoted+` mode=rw holders=shared-[0-9a-f]+ ahead=0\b`)
	third := createImage(t, p, "third", shared)
	thirdDone := third.startInBackground(ctx)
	waitForLog(t, p, `msg="waiting for shared VM" .*\benv=`+third.id+` profile=shared shared_vm=shared-[0-9a-f]+ .*why="another job is waiting for its disk `+quoted+`; 2 jobs attached"`)

	// The VM stays up through the first Remove: the second job writes in
	// it after, and the per-job job, which reads what it wrote, has not
	// started by then.
	first.remove(t)
	write(second, "second")
	notYet(t, perJobDone, "the per-job job's Start, while the second job runs in the shared VM,")
	second.remove(t)
	r := within(t, perJobDone, 5*time.Minute, "the per-job job's Start, once the shared jobs were removed,")
	if r.err != nil {
		t.Fatalf("the per-job job's Start: %v", r.err)
	}
	held := regexp.MustCompile(`^\[runner-microvm \d+\.\d\ds\] waiting for disk ` + quoted + ` \(held by shared VM shared \(shared-[0-9a-f]+\); 0 ahead\)\n$`)
	if !slices.ContainsFunc(r.lines, held.MatchString) {
		t.Errorf("the per-job job's setup log does not name the shared VM as the disk's holder:\n%s", strings.Join(r.lines, ""))
	}
	if code, out := as(t, perJob, "0", `test "$(cat /data/first)" = from-first && test "$(cat /data/second)" = from-second`); code != 0 {
		t.Errorf("the per-job job does not read what the shared jobs wrote: exited %d:\n%s", code, out)
	}
	write(perJob, "per-job")
	notYet(t, thirdDone, "the third shared job's Start, while the per-job job holds the disk,")

	perJob.remove(t)
	r = within(t, thirdDone, 5*time.Minute, "the third shared job's Start, once the per-job job was removed,")
	if r.err != nil {
		t.Fatalf("the third shared job's Start: %v", r.err)
	}
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`^\[runner-microvm \d+\.\d\ds\] waiting for shared VM shared: another job is waiting for its disk ` + quoted + `; 2 jobs attached\n$`),
		regexp.MustCompile(`^\[runner-microvm \d+\.\d\ds\] got shared VM shared \(image ` + regexp.QuoteMeta(ref) + `\) after \d+\.\d\ds\n$`),
		regexp.MustCompile(`^\[runner-microvm \d+\.\d\ds\] attached to shared VM shared, booted by this job\n$`),
	} {
		if !slices.ContainsFunc(r.lines, want.MatchString) {
			t.Errorf("the third shared job's setup log has no line matching %s:\n%s", want, strings.Join(r.lines, ""))
		}
	}
	if code, out := as(t, third, "0", `test "$(cat /data/per-job)" = from-per-job`); code != 0 {
		t.Errorf("the third shared job does not read what the per-job job wrote: exited %d:\n%s", code, out)
	}
}
