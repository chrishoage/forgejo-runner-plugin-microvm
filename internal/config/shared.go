// SPDX-License-Identifier: GPL-3.0-or-later

package config

import "slices"

// The guest directories a shared profile's jobs rely on (docs/architecture.md,
// Several jobs in one VM): SharedJobsDir holds each job's act path and temp
// directory, which Create returns, under a directory named by the job's
// environment id; AgentDir is the agent's own directory, which holds each
// job's private workspace and /tmp. internal/plugin returns the paths under
// SharedJobsDir from Create; the agent refuses a job whose paths overlap
// AgentDir, /tmp or the workspace parent.
const (
	SharedJobsDir = "/run/runner-microvm/jobs"
	AgentDir      = "/.runner-microvm"
)

// sharedDirs names each guest directory a shared profile's workdir_parent
// may not be at, under or above, for its errors: each job sees the
// workspace parent and /tmp private, and every job of the VM shares the
// tool cache, its act path's and temp directory's parent and the agent's
// directory.
var sharedDirs = []struct{ name, path string }{
	{"temp directory", TempPath},
	{"tool cache", ToolCachePath},
	{"directory of each job's act path and temp directory", SharedJobsDir},
	{"agent's directory", AgentDir},
}

// checkShared checks, in scope, what the profile prof's isolation needs of
// it, and sets its workdir_parent: workdir as the file sets it, nil when it
// doesn't or it is invalid, at workdirLine, 0 when the file doesn't set it.
// On a profile whose isolation is job, workdir_parent means nothing, so it
// is refused. On a shared profile it defaults to DefaultWorkdirParent, and
// may not be at, under or above the guest directories in sharedDirs. Each
// job of a shared profile sees the workspace parent and /tmp private, so a
// scratch path, a mount or a disk at or under either would be hidden from
// every job's steps, and is refused; a mount or a disk at or above
// SharedJobsDir would put every job's act path and temp directory in it, and
// is refused too. It reports whether the profile passes.
func (d *decoder) checkShared(scope string, prof *Profile, workdir *guestPath, workdirLine int, scratch, targets []guestPath) bool {
	if !prof.Shared() {
		if workdirLine != 0 {
			d.errorf(workdirLine, scope, "workdir_parent", "means something only on a profile with isolation: none")
			return false
		}
		return true
	}
	prof.WorkdirParent = DefaultWorkdirParent
	// An invalid workdir_parent is reported already.
	ok := workdirLine == 0 || workdir != nil
	if workdir != nil {
		prof.WorkdirParent = workdir.clean
		for _, g := range sharedDirs {
			var where string
			switch {
			case workdir.clean == g.path:
				where = "is"
			case within(workdir.clean, g.path):
				where = "is under"
			case within(g.path, workdir.clean):
				where = "is above"
			default:
				continue
			}
			d.errorf(workdir.line, scope, "workdir_parent", "%q %s the guest's %s, %s, which a shared profile's jobs need apart from their workspaces", workdir.raw, where, g.name, g.path)
			ok = false
		}
	}
	private := []struct{ name, path string }{{"workdir_parent", prof.WorkdirParent}, {"/tmp", TempPath}}
	for _, p := range append(slices.Clone(scratch), targets...) {
		in := scope + ": " + p.key
		key := "target"
		if p.key == "scratch_paths" {
			in, key = scope, p.key
		}
		for _, v := range private {
			if p.clean == v.path || within(p.clean, v.path) {
				d.errorf(p.line, in, key, "%q is at or under %s, %s, which each job of a shared profile sees private: it would be hidden from every job", p.raw, v.name, v.path)
				ok = false
			}
		}
		if key == "target" && (p.clean == SharedJobsDir || within(SharedJobsDir, p.clean)) {
			d.errorf(p.line, in, key, "%q is at or above %s, which holds each job's act path and temp directory on a shared profile", p.raw, SharedJobsDir)
			ok = false
		}
	}
	return ok
}
