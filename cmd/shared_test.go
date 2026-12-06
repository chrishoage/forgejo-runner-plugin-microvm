// SPDX-License-Identifier: GPL-3.0-or-later

//go:build kvm

package cmd_test

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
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
