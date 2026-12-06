// SPDX-License-Identifier: GPL-3.0-or-later

package config

import (
	"fmt"
	"strings"
	"testing"
)

// isolation takes job, the built-in value, and none, on any profile,
// default included; a shared profile's workdir_parent defaults to
// /workspace and is cleaned, and a profile whose isolation is job has none.
func TestIsolation(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t, `
profiles:
  default: {isolation: none}
  own: {isolation: job}
  plain: {}
  shared:
    isolation: none
    workdir_parent: /srv//build/
`)
	if b := BuiltinProfile(); b.Isolation != IsolationJob || b.Shared() || b.WorkdirParent != "" {
		t.Errorf("BuiltinProfile's isolation is %v (shared %v, workdir_parent %q), want job", b.Isolation, b.Shared(), b.WorkdirParent)
	}
	if IsolationJob.String() != "job" || IsolationNone.String() != "none" {
		t.Errorf("isolation's values print as %v and %v, want job and none", IsolationJob, IsolationNone)
	}
	for name, want := range map[string]struct {
		isolation Isolation
		workdir   string
	}{
		"default": {IsolationNone, "/workspace"},
		"own":     {IsolationJob, ""},
		"plain":   {IsolationJob, ""},
		"shared":  {IsolationNone, "/srv/build"},
	} {
		p := cfg.Profiles[name]
		if p.Isolation != want.isolation || p.WorkdirParent != want.workdir || p.Shared() != (want.isolation == IsolationNone) {
			t.Errorf("profile %s: isolation %v, workdir_parent %q, want %v and %q", name, p.Isolation, p.WorkdirParent, want.isolation, want.workdir)
		}
	}
}

// An unknown isolation value, and workdir_parent on a profile whose
// isolation is job, fail naming the line, the profile and the key, and so
// does a workdir_parent that is no guest path, or that is at, under or above
// one of the guest directories a shared profile's jobs need apart from their
// workspaces.
func TestInvalidIsolationFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		value, want string
	}{
		{"isolation: vm", `line 4: profile "big": isolation: must be job or none, not "vm"`},
		{"isolation: None", `line 4: profile "big": isolation: must be job or none, not "None"`},
		{"isolation: [none]", `line 4: profile "big": isolation: must be a string`},
		{"isolation:", `line 4: profile "big": isolation: has no value`},
		{"workdir_parent: /workspace", `line 4: profile "big": workdir_parent: means something only on a profile with isolation: none`},
		{"isolation: job\n    workdir_parent: /w", `line 5: profile "big": workdir_parent: means something only on a profile with isolation: none`},
		{"isolation: none\n    workdir_parent: w", `line 5: profile "big": workdir_parent: "w" is not an absolute path`},
		{"isolation: none\n    workdir_parent: /", `line 5: profile "big": workdir_parent: "/" is the root`},
		{"isolation: none\n    workdir_parent: /proc/w", `line 5: profile "big": workdir_parent: "/proc/w" is under /proc`},
		{"isolation: none\n    workdir_parent:", `line 5: profile "big": workdir_parent: has no value`},
		{"isolation: none\n    workdir_parent: /tmp", `line 5: profile "big": workdir_parent: "/tmp" is the guest's temp directory, /tmp`},
		{"isolation: none\n    workdir_parent: /tmp/w", `line 5: profile "big": workdir_parent: "/tmp/w" is under the guest's temp directory, /tmp`},
		{"isolation: none\n    workdir_parent: /opt", `line 5: profile "big": workdir_parent: "/opt" is above the guest's tool cache, /opt/hostedtoolcache`},
		{"isolation: none\n    workdir_parent: /run", `line 5: profile "big": workdir_parent: "/run" is above the guest's directory of each job's act path and temp directory, /run/runner-microvm/jobs`},
		{"isolation: none\n    workdir_parent: /.runner-microvm/w", `line 5: profile "big": workdir_parent: "/.runner-microvm/w" is under the guest's agent's directory, /.runner-microvm`},
	} {
		path, msg := loadErr(t, "profiles:\n  ok: {}\n  big:\n    "+tc.value+"\n")
		wantErr(t, path, msg, tc.want)
	}
}

// On a shared profile, each job sees the workspace parent and /tmp private,
// so a scratch path, a mount or a disk at or under either fails, naming it,
// as does a mount or a disk at or above the directory that holds each job's
// act path and temp directory; on a profile whose isolation is job, the
// same paths load.
func TestSharedProfileRefusesHiddenPaths(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	for _, tc := range []struct {
		keys, want string
	}{
		{"scratch_paths: [/tmp]", `line 5: profile "big": scratch_paths: "/tmp" is at or under /tmp, /tmp, which each job of a shared profile sees private`},
		{"scratch_paths: [/tmp/cache]", `line 5: profile "big": scratch_paths: "/tmp/cache" is at or under /tmp`},
		{"scratch_paths: [/workspace]", `line 5: profile "big": scratch_paths: "/workspace" is at or under workdir_parent, /workspace`},
		{"scratch_paths: [/workspace/o/r/node_modules]", `line 5: profile "big": scratch_paths: "/workspace/o/r/node_modules" is at or under workdir_parent, /workspace`},
		{"workdir_parent: /srv\n    scratch_paths: [/srv/x]", `line 6: profile "big": scratch_paths: "/srv/x" is at or under workdir_parent, /srv`},
		{fmt.Sprintf("mounts: [{source: %s, target: /tmp/data}]", src), `line 5: profile "big": mounts: target: "/tmp/data" is at or under /tmp`},
		{fmt.Sprintf("mounts: [{source: %s, target: /workspace/data}]", src), `line 5: profile "big": mounts: target: "/workspace/data" is at or under workdir_parent, /workspace`},
		{fmt.Sprintf("mounts: [{source: %s, target: /run}]", src), `line 5: profile "big": mounts: target: "/run" is at or above /run/runner-microvm/jobs, which holds each job's act path and temp directory`},
		{fmt.Sprintf("mounts: [{source: %s, target: /run/runner-microvm/jobs}]", src), `line 5: profile "big": mounts: target: "/run/runner-microvm/jobs" is at or above /run/runner-microvm/jobs`},
	} {
		path, msg := loadErr(t, "profiles:\n  ok: {}\n  big:\n    isolation: none\n    "+tc.keys+"\n")
		wantErr(t, path, msg, tc.want)
		// The same keys load on a profile of a VM per job, but for a
		// workdir_parent, which means nothing there.
		if !strings.Contains(tc.keys, "workdir_parent") {
			mustLoad(t, "profiles:\n  big:\n    "+tc.keys+"\n")
		}
	}
	// A path beside them loads.
	mustLoad(t, fmt.Sprintf("profiles:\n  big:\n    isolation: none\n    scratch_paths: [/var/lib/docker, /run]\n    mounts: [{source: %s, target: /run/data}]\n", src))
}
