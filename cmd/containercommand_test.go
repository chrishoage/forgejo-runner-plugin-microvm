// SPDX-License-Identifier: GPL-3.0-or-later

//go:build kvm

package cmd_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"code.forgejo.org/forgejo/runner/v13/act/container"
	actplugin "code.forgejo.org/forgejo/runner/v13/act/plugin"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
)

// commandJob is a workflow job named cc on label, whose steps run each
// script in turn.
func commandJob(label string, scripts ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  cc:\n    runs-on: %s\n    steps:\n", label)
	for _, s := range scripts {
		fmt.Fprintf(&b, "      - shell: sh -e {0}\n        run: |\n          %s\n", strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n          "))
	}
	return b.String()
}

// Through forgejo-runner's own job executor, a profile with
// container_command: image runs the job's container's image's command
// beside the steps, and its HEALTHCHECK gates Start: the command writes a
// file a second after it starts and stays in the foreground, the check
// passes once the file exists, the first step reads it, and the next finds
// the command among the guest's processes. Under none, the same image's
// command is not among them, nor is its file. A command that exits after
// Start fails the job's next Exec with the job's container's exit
// (nextExecAfterExit), and an image with neither an Entrypoint nor a Cmd
// fails Start, naming it.
// One job at a time: one small VM.
func TestTheContainersCommand(t *testing.T) {
	t.Parallel()
	p := startPluginWith(t, buildPlugin(t), `profiles:
  cc:
    cpus: 1
    memory_mib: 256
    scratch_gib: 2
    container_command: image
  plain:
    cpus: 1
    memory_mib: 256
    scratch_gib: 2
`)
	ready := serviceImage(t, "cc-ready", `sleep 1
echo made by the image > /cc-ready
exec sleep 3600`, &v1.HealthConfig{Test: []string{"CMD-SHELL", "test -e /cc-ready"}, Interval: 500 * time.Millisecond, Retries: 100})
	labels := map[string]string{"microvm-cc": ready + ";profile=cc", "microvm-plain": ready + ";profile=plain"}

	// commandRuns lists every guest process's command line, then greps it
	// for the image's command: its shell, whose script holds the echo's
	// text, or the sleep it then execs. Started, the command stays in the
	// foreground, so it runs at every step, and StartService returns only
	// once it has started, before Start does: no wait or timing in it.
	const commandRuns = `for f in /proc/[0-9]*/cmdline; do tr '\0' ' ' < "$f" || true; echo; done > /tmp/cmdlines
grep -q -e 'made by the image' -e '^sleep 3600 $' /tmp/cmdlines`
	log, err := runWorkflowOn(t, p, writeWorkflow(t, commandJob("microvm-cc", `echo "the step reads: $(cat /cc-ready)"`, commandRuns)), labels)
	if err != nil {
		t.Fatalf("the workflow under container_command image failed: %v", err)
	}
	const at = `\[runner-microvm \d+\.\d\ds\] `
	healthy := regexp.MustCompile(at + `VM (\S+) \(1 CPUs, 256 MiB\) ready in (?s:.*)` + at + `waiting for VM (\S+) to be healthy(?s:.*)` +
		at + `VM (\S+) healthy after \d+\.\d\ds(?s:.*)` + at + `started in (?s:.*)the step reads: made by the image`)
	if m := healthy.FindStringSubmatch(log); m == nil || m[2] != m[1] || m[3] != m[1] {
		t.Errorf("the job log does not show Start waiting for the job's container's health, then the step reading the file:\n%s", log)
	}

	if _, err := runWorkflowOn(t, p, writeWorkflow(t, commandJob("microvm-plain", `if `+commandRuns+`; then echo "the image's command runs"; exit 1; fi
test ! -e /cc-ready`)), labels); err != nil {
		t.Errorf("under container_command none, the image's command ran: %v", err)
	}

	exits := serviceImage(t, "cc-exits", `while [ ! -e /cc-stop ]; do sleep 0.1; done
echo "the command stops"
exit 7`, nil)
	nextExecAfterExit(t, p, exits+";profile=cc")

	base, host := baseImage(t)
	cfg, err := base.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Config
	c.Entrypoint, c.Cmd = nil, nil
	img, err := mutate.Config(base, c)
	if err != nil {
		t.Fatal(err)
	}
	none := pushImage(t, host, "cc-none", img)
	log, err = runWorkflowOn(t, p, writeWorkflow(t, commandJob("microvm-cc", `echo "a step" ran`)), map[string]string{"microvm-cc": none + ";profile=cc"})
	if err == nil {
		t.Fatal("the workflow whose image has no command succeeded under container_command image")
	}
	want := "image " + none + ": it has neither an Entrypoint nor a Cmd, so the job's container has no command to run"
	if !strings.Contains(log, want) && !strings.Contains(err.Error(), want) {
		t.Errorf("neither the job log nor the error (%v) shows %q", err, want)
	}
	if strings.Contains(log, "a step ran") {
		t.Error("a step ran in a job whose Start failed")
	}
}

// nextExecAfterExit drives a job on labelArg, whose image's command exits 7
// once /cc-stop exists, through forgejo-runner's own plugin client, as its
// job executor does: an Exec creates /cc-stop and succeeds, and once the
// plugin has logged the job's container's VM's death, the next Exec fails
// with its exit and its console tail, and runs nothing. The job executor
// can't time this: after a step it reads the step's files out first, so its
// next call would be a CopyOut, or race the command's exit.
func nextExecAfterExit(t *testing.T, p *plugin, labelArg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	client, err := actplugin.NewClient(ctx, "unix://"+p.sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	out := &syncBuffer{}
	env := client.NewEnvironment(&container.NewContainerInput{Name: "cc-exits", WorkingDir: "/", Stdout: out, Stderr: out}, nil, labelArg, 10*time.Minute)
	if err := env.Create(nil, nil)(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := env.Remove()(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("Remove: %v", err)
		}
	}()
	if err := env.Start(false)(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := env.Exec([]string{"touch", "/cc-stop"}, nil, "", "")(ctx); err != nil {
		t.Fatalf("the Exec that stops the command: %v", err)
	}
	waitForLog(t, p, `msg="the job's VM died; its calls fail until the runner removes it"`)
	err = env.Exec([]string{"echo", "a later Exec ran"}, nil, "", "")(ctx)
	if err == nil {
		t.Fatal("an Exec after the job's container's command exited succeeded")
	}
	if !regexp.MustCompile(`VM \S+ exited \(7\)`).MatchString(err.Error()) || !strings.Contains(err.Error(), "the command stops") {
		t.Errorf("the next Exec failed with %v; want the job's container's exit (7) and its console tail", err)
	}
	if strings.Contains(out.String(), "a later Exec ran") {
		t.Errorf("the next Exec ran: %s", out)
	}
}
