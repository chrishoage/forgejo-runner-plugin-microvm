# Shared profiles run their jobs in a VM the plugin owns

A profile with `isolation: none` is a shared profile: every job on a label that names it runs in the profile's one shared VM, as forgejo-runner's host mode runs jobs on one machine. The plugin owns the shared VM as an internal job of one VM outside the job table, with its own environment id, job process, job network, disk locks, logs and context. The first job that needs it boots it, from its label's image and its copy of the profile; every job that arrives while it runs attaches to it; each job's Remove ends the job in the VM, killing its processes and writing its writes through to the host; the VM stops, flushed, when its last job leaves. This reverses [ADR 0002](0002-job-process-with-vm-child.md)'s "one job process per job owns everything belonging to it" for shared profiles: the VM's job process belongs to no job.

Jobs in a shared VM get an act path, a temp directory, a workspace and a `/tmp` of their own, and a cgroup that their end kills. They share everything else: the VM's root filesystem and `HOME`, the tool cache, its read-write disks, the daemons its image's command starts, its hostname, address and port space. They give up every boundary between each other: each runs as root in the one VM, and can read every other job's environment, `GITHUB_TOKEN` and secrets included, reach its files and signal its processes. In return, what the VM builds up (a container store on its disk, a warm daemon, a cache) serves every job, and a job attaching to a running VM boots nothing.

## Considered options

- **Each job its own VM, sharing a read-write disk in turn:** what a profile without `isolation` already gives; jobs then run one at a time on the disk, and every job pays a boot and a cold daemon.
- **The first job owns the VM, and later jobs borrow it:** cancelling or removing that job would end every job in the VM, and its Remove would have to wait for the last one.
- **A VM per job kept warm and reused for one job at a time:** keeps jobs apart, but shares nothing between jobs running at once; it remains a possible later `isolation` value.

## Consequences

- The plugin has job processes that belong to no job. It boots each shared VM under its own context, so a cancelled Start cancels nothing for the jobs waiting on the same boot, and a plugin that exits stops every shared VM still running, flushed.
- A shared VM takes its memory and its disks' places in their queues once, at its boot, until its stop. A job on another profile that wants its read-write disk waits for the VM to stop.
- The shared VM's logs span every job that used it and can't be split by job; a job in it has no job process log of its own beyond a pointer to the VM's.
- Every job in the VM has the VM's hostname, an exception to GST-12, and one address and port space, as in host mode: per-job hostnames would need a UTS namespace per job, and per-job networks a NIC per job, which libkrun can't add to a running VM.
- Services and a workflow's own `container:` image are refused on a shared label: a service's VM would sit on a job network the shared VM isn't on, and a `container:` image would need a VM of its own.
