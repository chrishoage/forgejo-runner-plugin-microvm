# Configuration reference

Everything an operator sets for `runner-microvm` is in one YAML file, the config file. This page is the one place its keys are listed: each key, its built-in value (the value it takes when the file leaves it out), what it means, and what makes it invalid. Why each rule is as it is lives in [`architecture.md`](architecture.md) (Configuration).

Examples, each a complete file that the tests run through the same checks as `runner-microvm check`:

- [`examples/config-minimal.yaml`](examples/config-minimal.yaml): a `default` profile and nothing else.
- [`examples/config-plugin-level.yaml`](examples/config-plugin-level.yaml): every plugin-level key.
- [`examples/config-profiles.yaml`](examples/config-profiles.yaml): profiles with scratch paths, mounts and disks, sharing values through a YAML anchor.
- [`examples/config-shared.yaml`](examples/config-shared.yaml): a shared profile, whose jobs run in one VM, with a read-write disk and `container_command: image`.

## The config file

- **The plugin reads `/etc/runner-microvm/config.yaml`, or the file the environment variable `RUNNER_MICROVM_CONFIG` names.** A relative path in the variable is made absolute once, at startup. `RUNNER_MICROVM_CONFIG` is the only setting of the plugin's own read from the environment: every other setting is a key in the file.
- **No file at the default path, or an empty file (or one holding only comments), means every setting takes its built-in value,** and the plugin logs that it found none.
- **A missing file that `RUNNER_MICROVM_CONFIG` names stops startup,** and so does a file that exists but can't be read, including a symlink, at the default path or on the way to it, whose target is gone.
- **The file must be a regular file:** a FIFO, a device or a directory is a file that can't be read.
- **Every key is optional.** The top level is a mapping of the plugin-level keys and `profiles`; the file holds one YAML document.

## Checking a file

```sh
runner-microvm check
RUNNER_MICROVM_CONFIG=/path/to/new.yaml runner-microvm check
```

`check` reads the file `serve` would read and runs every check `serve` runs on it at startup. It takes no arguments.

- A valid file prints `config <path>: valid` and exits 0; with no file at the default path it prints `no config file at /etc/runner-microvm/config.yaml: every setting takes its built-in value` and exits 0.
- An invalid file prints every error, one per line, and exits 1. Each error names the file, the line, the key and, inside `profiles`, the profile:

  ```
  config /etc/runner-microvm/config.yaml: line 12: profile "big": cpus: must be from 1 to 255, not 0
  ```

- Mount and disk sources are checked on the host `check` runs on, so run it as the plugin's user, on the plugin's host.

Run `check` before a reload or a restart, rather than reading the log afterwards.

## Reload

- **`SIGHUP` reloads the config file** (`systemctl reload` sends it when the unit has `ExecReload=kill -HUP $MAINPID`). Nothing else does: the plugin doesn't watch the file.
- **Only `profiles` reload.** A plugin-level key whose value in the file differs from the running one is logged by name, with both values, as `a changed setting takes effect only at a restart`, and the running value stays until a restart.
- **A reload reads the same file startup read, under the same rules, and validates the whole file.** Its profiles are checked against the running `max_memory_mib`, not a new value in the file.
- **A failed reload keeps the running config entirely,** and logs `reload failed: kept the running config` with the same errors `check` prints. A mount or disk source that is gone fails a reload.
- **A job keeps the copy of its profile taken at Create.** A reload changes only later jobs, never one already created, even one not yet started.

`SIGTERM` and `SIGINT` drain the plugin; a second one ends it at once.

## Plugin-level keys

Read at startup only (see Reload, above).

| Key | Built-in value | Meaning | Valid values |
|---|---|---|---|
| `listen` | `unix:///run/runner-microvm/runner-microvm.sock` | The unix socket the runner connects to: the runner's `plugins.<key>.address`. The socket is mode 0660, so a runner in its group can connect. | `unix://` followed by an absolute path, not `/` |
| `state_dir` | `/var/lib/runner-microvm` | Scratch disks, job logs, kept logs, the job binary and agent | an absolute path |
| `cache_dir` | `/var/cache/runner-microvm` | The image cache | an absolute path |
| `runtime_dir` | `/run/runner-microvm/jobs` | Per-job runtime files: each VM's agent socket | an absolute path |
| `max_memory_mib` | unset | The memory budget: the cap on the sum of `memory_mib` over every running VM. A job waits at Start until it fits. Unset or `0` means no limit. | an integer, 0 or more |
| `cache_max_gib` | `20` | The image cache's size cap, in GiB. `0` keeps no layer that no VM is using. | an integer from 0 to 8589934591 |
| `lib_dir` | unset | The directory libkrun and libkrunfw are loaded from, and only from. Unset loads them by soname through the system's dynamic loader. | an absolute path |
| `libkrun_log_level` | `warn` | libkrun's log level, in each VM's log | `warn`, `info`, `debug` or `trace` |
| `log_level` | `info` | The log level of the plugin, every job process, every VM child and every agent | `debug`, `info`, `warn` or `error` |
| `keep_job_logs` | `false` | `true` makes Remove move each job's logs to `<state_dir>/logs/<environment id>/` instead of deleting them. The plugin never deletes kept logs. | a boolean (see [General rules](#general-rules)) |

- **A plugin-level `0` is taken literally,** except `max_memory_mib`, where `0` means no limit.
- **The directories must not collide.** `state_dir`, `cache_dir` and `runtime_dir` must be distinct, and none may be inside another. The socket's directory (the directory of `listen`'s path) may be `runtime_dir` or its direct parent, as the built-in values have it; otherwise it follows the same rule. The socket may not be one of the directories, and no path may be the `lock` file in one of them. Paths are compared with symlinks resolved. Each error names both keys.
- Missing directories are created at startup; `check` only reads.

## Profiles

`profiles` maps a profile's name to its keys. A label picks a profile; the profile is the shape of every VM of the job, the job's container and each of its services, and their storage: all of it the job's container's, its read-only part each service's too.

- **A name matches `[a-z0-9][a-z0-9_-]*`.** Any other name could never appear in a label.
- **A label without `;profile=` uses the profile named `default`.** When the file defines no `default`, it is every built-in value; `;profile=default` gets the same.
- **Profiles don't inherit from each other, `default` included.** Each profile is the built-in values plus its own keys. A profile with no keys (`name:` or `name: {}`) is all built-in values.
- **To share values, put a YAML anchor on a profile and merge it into others with `<<`:**

  ```yaml
  profiles:
    default: &base
      cpus: 2
      scratch_paths: [/root/.cache]
    big:
      <<: *base
      cpus: 8          # an explicit key wins over a merged one
  ```

  The decoder expands merges itself; an error in a merged key names the line it is written on and the profile it was merged into. A mapping that merges itself fails, and so do merges that expand to more than 100,000 keys. A key outside the known ones, such as Compose's `x-` keys, is not a place to keep an anchor: put it on a profile.
- **When `max_memory_mib` is set, a profile whose `memory_mib`, its own or the built-in value, is more than it stops startup,** naming both values: no job on it could ever run. The implicit `default` isn't checked, since the file doesn't define it; a job on it that needs more fails at Create.
- **A job with services needs the profile's `memory_mib` once for each VM:** the job's container and each service. One whose need is more than `max_memory_mib` fails at Create, naming the need.

## Profile keys

Reloaded on `SIGHUP`. A key left out takes its built-in value. A job's services take `cpus`, `memory_mib`, `scratch_gib`, `scratch_paths` and `force_pull` from the job's profile, as its container does, and every entry of `mounts` and `disks` whose `read_write` is `false`, in the profile's order, at the same targets: a service may need the same read-only data as the steps, such as certificates, seeded data or a tool tree. A read-write entry stays the job's container's alone, since a read-write disk can't be attached to two VMs and only the job's container writes the job's storage. No key keeps a read-only entry from the services. A target a service's image can't take, such as a regular file there, fails the job's Start, naming the service's VM and the target.

| Key | Built-in value | Meaning | Valid values |
|---|---|---|---|
| `cpus` | `2` | Each VM's vCPUs, a service's too | an integer from 1 to 255 |
| `memory_mib` | `1024` | Each VM's memory, in MiB, a service's too; the job's share of the memory budget is this once for each of its VMs | an integer from 1 to 4294967295 |
| `scratch_gib` | `10` | The size of each VM's scratch disk, a service's too, fresh for every job, that holds every change the job makes to the VM's root filesystem | an integer from 1 to 8589934591 |
| `scratch_paths` | `[]` | Guest directories kept on the scratch disk instead of the overlay, in each VM, a service's too: each starts empty at every boot, hiding what the image has there | a list of guest paths (below), each listed once |
| `mounts` | `[]` | Host directories shared into the job's container; each read-only one into each service too, never a read-write one | a list of entries (below); each source an existing directory |
| `disks` | `[]` | Host files attached to the job's container as block devices, each mounted at its target; each read-only one to each service too, never a read-write one | a list of entries (below); each source an existing regular file |
| `force_pull` | `false` | `true` looks each image's tag up in the registry on every Start, a service's too, even when the image cache holds it; a registry error then fails the Start | a boolean (see [General rules](#general-rules)) |
| `container_command` | `none` | What the job's container's VM runs beside the steps: `none`, nothing; `image`, its image's command, its `ENTRYPOINT` followed by its `CMD`, the way a service's VM runs its own (below). Services always run their image's command, whatever this says. **Experimental:** to be removed (below). | `none` or `image` |
| `isolation` | `job` | What keeps the profile's jobs apart: `job`, a VM of its own for each job; `none`, every job on the profile in one shared VM, with no security boundary between them ([Shared profiles](#shared-profiles), below). Allowed on any profile, `default` included. **Unstable** (see [General rules](#general-rules)). | `job` or `none` |
| `workdir_parent` | `/workspace` with `isolation: none`; none otherwise | The runner's `container.workdir_parent`, under which the runner puts each job's `GITHUB_WORKSPACE`: in a shared VM, each job sees a private directory there. Only on a profile with `isolation: none`. **Unstable**. | a guest path (below), not at, under or above `/tmp`, `/opt/hostedtoolcache`, `/run/runner-microvm/jobs` or `/.runner-microvm` |

- **`0` is invalid for `cpus`, `memory_mib` and `scratch_gib`:** leave the key out to get the built-in value.
- **The upper limits are only the ones past which the VM can't work:** 255 vCPUs and `memory_mib` within a 32-bit count, libkrun's own fields, and a scratch size whose byte count fits a signed 64-bit integer. There is no minimum memory: a VM too small to boot fails Start with its console.
- **`container_command` is experimental, a stopgap that will be removed.** A workflow can already say what its job's container runs, with `entrypoint` and `init` under `jobs.<job_id>.container`, but forgejo-runner's plugin protocol doesn't yet pass those keys to a plugin. Once it does, the workflow's own keys become the way to run a command in the job's container, and this key goes away. Until then, a profile that sets it accepts that its behaviour may change between releases and that it may be removed with no deprecation period beyond what the changelog states.
- **`container_command: image` lets the job's image run a daemon the steps use, which the image itself starts and health-checks;** the plugin knows nothing of what runs. With `none`, as under forgejo-runner's Docker backend, the job's container runs no command of its image's, since most job images' commands, such as a shell or `node`, exit at once. Under `image`:
  - the command runs as a service's does: as the image's `USER`, in its `WORKDIR`, with the image's environment only, its output in the VM's console, kept with the job logs on the host;
  - the image's `HEALTHCHECK`, if it has one, gates Start as a service's does, so the first step runs once it passes, and an unhealthy check fails Start with its output;
  - an image with neither an `ENTRYPOINT` nor a `CMD` fails Start, naming the image;
  - any exit of the command, 0 included, stops the VM and fails the job at its next step, so an image whose entrypoint starts a daemon in the background must keep a process in the foreground;
  - it applies to whatever image the job's container has, a workflow's own `container:` image included.
- **`workdir_parent` must be the runner's `container.workdir_parent`.** A step whose `GITHUB_WORKSPACE` isn't under it fails before it starts, naming both, so a value that has drifted from the runner's config fails loudly instead of letting jobs share a workspace.
- **At most 3 mounts plus disks in one profile,** on x86_64, the only supported architecture: libkrun gives a VM 11 device interrupt lines, and every VM already uses 8. More stops startup at the later of the `mounts` and `disks` keys.

### Guest paths

A scratch path, and a mount's or disk's target, is a guest path:

- absolute, and cleaned (`/a/./b/` is `/a/b`);
- not `/`, and not `/proc`, `/sys` or `/dev` or under them;
- with no NUL byte.

Scratch paths may be nested (`/a` and `/a/b`).

### Mount and disk entries

Each entry of `mounts` and `disks` is a mapping of these keys:

| Key | Built-in value | Meaning | Valid values |
|---|---|---|---|
| `source` | none: required | The host path: a directory for a mount, a regular file for a disk | an absolute path that exists when the file is read; a symlink to the right kind of file is followed |
| `target` | none: required | Where the guest sees it | a guest path (above) |
| `read_write` | `false` | `true` lets the job write it; `false` shares it read-only, which the guest can't undo, even by remounting | a boolean (see [General rules](#general-rules)) |

Their checks, all made when the file is read:

- **A source must exist,** a directory for a mount, a regular file for a disk; a block device is not a disk source. The job process checks it again at Start, so a source removed since fails that Start, naming it.
- **A target is used once across `mounts` and `disks`, and may not be under another mount or disk target in the same profile.**
- **A target may not be one of the profile's `scratch_paths`, nor above one,** since one would hide the other. A target under a scratch path is fine: mounts and disks are mounted after the scratch paths.
- **A target may not be one of the guest's own directories, nor above one:** the act path `/var/run/act`, the tool cache `/opt/hostedtoolcache` and the temp directory `/tmp`. So `/var`, `/opt` and `/tmp` are refused, and `/opt/tools` or `/opt/hostedtoolcache/go` are fine.
- **A disk source listed twice in one profile must be read-only both times.** Two entries are the same disk when their paths match or they are the same file through a symlink or a hard link.

What the job sees:

- **A disk holds a whole filesystem: ext4 or EROFS read-only, ext4 read-write.** Anything else fails Start. The operator creates and formats the file.
- **Only one job at a time has a read-write disk; read-only users share one.** A job whose disk is in use waits at Start, in arrival order, until it is free, or until it is cancelled or times out. A disk held by a process outside the plugin fails Start with `disk <source> is in use by another process`.
- **A read-write disk's data is flushed when its job ends normally.** A killed VM or plugin may lose its last writes.
- **On a read-write mount, files a job creates as root are owned by the plugin's user when the plugin runs unprivileged;** a job user with another uid can't create files there, and `chown` fails. With the plugin running as root, files get the guest's uid and gid.

## Shared profiles

A profile with `isolation: none` is a shared profile: every job on a label that names it runs in the profile's one shared VM, as forgejo-runner's host mode runs jobs on one machine, instead of each job booting a VM of its own. Jobs keep what the VM's read-write disks, daemons and caches build up, and run at once in it. **It is not a security boundary:** every job runs as root in the one VM, and can read every other job's environment, `GITHUB_TOKEN` and secrets included, reach its files and signal its processes. Offer a shared label only to repositories that trust each other ([`operating.md`](operating.md), Shared profiles).

- **The first job on the profile boots its shared VM, from its label's image; every job that arrives while it runs attaches to it, unless another job already waits for the VM (below).** The VM stops, flushed, when its last job is removed, and the next job boots a fresh one. A VM whose command, or the VM itself, exits fails every job in it at its next step.
- **Each job has its own act path and temp directory, under `/run/runner-microvm/jobs/<environment id>/`, its own workspace over `workdir_parent`, and its own `/tmp`.** Everything else in the VM is shared, `HOME` and the tool cache included, as in host mode. **A daemon the VM runs, such as the image's command under `container_command: image`, sees the VM's own `workdir_parent` and `/tmp`, not a job's private ones:** a step that hands it `$GITHUB_WORKSPACE` or a path under `/tmp`, such as a bind mount for a container, hands it a shared, empty directory. Hand it a path under the job's act path or temp directory instead, which every process in the VM sees. A job's processes are killed at its Remove, also those it left in the background, and its writes to the VM's read-write storage are written through to the host.
- **Every job in the VM has the VM's hostname, the profile's name made a DNS label,** one address and one port space: two jobs' services listening on one port collide, as in host mode.
- **The profile's keys apply to the VM, once, at its boot:** `cpus`, `memory_mib`, `scratch_gib`, `scratch_paths`, `mounts` and `disks` are the VM's; `force_pull` looks the image up when the VM boots, never when a job attaches; `container_command: image` starts the image's command when the VM boots, and its `HEALTHCHECK` gates every job waiting on that boot, while a job attaching to a running VM starts nothing. The command's exit stops the VM.
- **The VM takes `memory_mib` from `max_memory_mib` once, from its boot to its stop, and each of its disks one place in that disk's queue;** attached jobs take nothing more. So a job on another profile that wants a shared VM's read-write disk, or to write a disk the VM reads, waits until the VM stops, and the shared-profile jobs arriving after it wait behind it instead of attaching: the VM empties and stops, the job gets the disk, and a later shared-profile job boots a fresh VM. A job waiting for memory while the VM runs does the same: the shared-profile jobs arriving after it wait behind it, their setup log saying `waiting for shared VM <profile>: another job is waiting for memory; <n> jobs attached`, until the VM stops and the job gets its memory.
- **The VM keeps the image it booted from and the profile as it was when it booted, until it stops, so a label with another image, or a reload, makes the profile's jobs take turns.** A job whose label gives another image than the running VM's, or that has the profile as reloaded (or as before a reload, meeting a VM booted after it), waits for the VM to empty and stop, then boots a VM from its own image and profile; the jobs arriving after it wait behind it. Its setup log says why, e.g. `waiting for shared VM nix: it is running image nixos/nix:2.24, this job's label gives image nixos/nix:2.28; 3 jobs attached`, and a job queued behind it `waiting for shared VM nix: a job with another image is waiting for it to stop`, then `got shared VM nix (image nixos/nix:2.28) after 42.10s` once its own VM can boot; the plugin's log has a `warn`. Nothing is shown when two images never overlap in time.
- **Refused at Create:** a job with `services:`, and a job with its own `container:` image, each naming the label.
- **Cap how many jobs run in the VM with the runner's `capacity`:** register a separate runner for the shared label, with its own `capacity`. The plugin has no key of its own for it.
- **Paths a job sees private can't hold the profile's own:** a scratch path, a mount or a disk at or under `workdir_parent` or `/tmp` would be hidden from every job, and stops startup; so does a mount or a disk at or above `/run/runner-microvm/jobs`.

## General rules

Each of these stops startup, fails a reload and fails `check`:

- **an unknown key,** at the top level (`x-` keys included), in a profile, or in a mount or disk entry;
- **a key set twice in one mapping,** naming both lines;
- **a key with no value** (`state_dir:`, or `~` or `null` as the value), or **a value of the wrong type:** a quoted number is a string, and a boolean is one of `true`, `True`, `TRUE`, `false`, `False` and `FALSE`, unquoted or tagged `!!bool` (`"true"`, `tRUE`, `yes` and `on` are not);
- **a relative path** in any path key;
- **a YAML syntax error,** with the library's line, **a second YAML document,** or **a top level that isn't a mapping.**

**Unstable** marks a key that is meant to stay, but whose values and behaviour may change between releases, each change in the changelog. **Experimental** marks a stopgap that will be removed once forgejo-runner's plugin protocol makes it unneeded, such as `container_command`.

Two keys may have no value: `profiles:` defines no profiles, as leaving it out does, and a profile's name with no value (`name:`) is all built-in values.

Every error in the file is reported, not only the first.

## Labels

A label in the runner's config routes jobs to the plugin and picks their image and profile:

```
<runner label>:<plugins key>://<image>[;profile=<name>]
```

```yaml
runner:
  labels:
    - "microvm:runner-microvm://node:22"
    - "microvm-persist:runner-microvm://registry.example/ci/build:1;profile=persist"
    - "microvm-big:runner-microvm://;profile=big"
plugins:
  runner-microvm:             # the plugins key: the label's scheme
    address: "unix:///run/runner-microvm/runner-microvm.sock"   # listen
```

- **`<plugins key>` is the key under the runner config's `plugins:`,** chosen by the operator. The runner passes the plugin what follows `<plugins key>:`, less a leading `//`.
- **`<image>` is any OCI image reference.** A job's `container:` image replaces it; the label's profile still applies.
- **The image may be empty** (`runner-microvm://;profile=big`): the job must then bring its own `container:` image. A job with no image in either place fails.
- **After the image, only `;profile=<name>` may follow, once.** Anything else, an empty name, a second `;` or a trailing `;` fails the job's Create with `InvalidArgument`, naming the label. Matching is exact and case-sensitive.
- **A profile the file doesn't define fails Create** with `label "<label>": unknown profile "<name>"`, except `default`, which always exists.
- **The runner's `plugins.<key>.options` map is not used.**
