# The provider contract

There is one interface, `models.Provider`, and each substrate has one implementation of it. The
code is in `models/provider.go`. This page says what the signatures cannot.

## The substrates

`shard daemon --provider <name>` picks one substrate for the whole host, and every sandbox on that
host runs on it. Each record names the substrate that made it. A root that holds records refuses
any other `--provider`, because the other substrate has never heard of those sandboxes.

| | gVisor (`gvisor`) | Sysbox (`sysbox`) | runc (`runc`) | vz (`vz`) | Firecracker (`firecracker`) |
|---|---|---|---|---|---|
| Isolation | a user-space kernel, `runsc` | a Linux container, `sysbox-runc`, with a user namespace and virtualised `/proc` and `/sys` | **none**: a Linux container, `runc`, on the host kernel with no user namespace | a VM per sandbox on Virtualization.framework, one `shard-vz-shim` each | a microVM, needs `/dev/kvm` |
| Syscall cost | high on file-heavy work (`npm install`, `git clone`) | near native | near native | near native | near native |
| Docker inside | no | yes | no | yes | yes |
| systemd as PID 1 | no | no | no | no | no |
| Tenancy | many tenants on one host | **one tenant per host** (see the Sysbox section) | **one tenant per host**, and only code you trust | many tenants on one Mac | many tenants on one host |
| Exit code | host-verified, behind the sentry, but an `exec` of code the sandbox controls can forge a named process's (see "Who may start or stop a named process") | **guest-attested**, and lost if PID 1 dies while the daemon is down or the daemon dies mid-stop (see the Sysbox section) | **guest-attested**, because guest root is host root | host-verified, behind the VM | host-verified, behind the VM |
| Status | every verb | every required verb, no optional verb | every required verb, no optional verb | every verb on Apple silicon with macOS 14+; no pause or resume on 13 or on Intel | every verb |

The capability table uses the CLI names. The first row holds the required verbs. The other rows are
the optional verbs, the swap file, the resize and the rebuild. `Capabilities` has a flag for each of them except
the resize of memory, vCPUs and swap, and the daemon refuses the ones a substrate lacks.

| Verb | gVisor | Sysbox | runc | vz | Firecracker |
|---|---|---|---|---|---|
| `create`, `start`, `stop`, `remove`, `snapshot create`, `exec`, `run`, `ps`, `logs`, `kill`, `inspect` | yes | yes | yes | yes | yes |
| `pause` | yes | **no** | **no** | Apple silicon on macOS 14+, **no** on 13 or on Intel | yes |
| `resume` | yes | **no** | **no** | Apple silicon on macOS 14+, **no** on 13 or on Intel | yes |
| `fork` of a running sandbox | yes | **no** | **no** | Apple silicon on macOS 14+, **no** on 13 or on Intel | yes |
| `port` | yes | yes | yes | yes | yes |
| `--swap` above 0 | **no** | **no** | **no** | yes | yes |
| `resize` of memory, vCPUs and swap | yes | yes | yes | yes | yes |
| `resize --disk` that grows the disk | yes | yes | yes | yes | yes |
| `rebuild` onto another image | yes | yes | yes | **no** | **no** |

### What a host picks without --provider

`--provider` wins over the host. Over a root, it must name the substrate that made the root.
Without the flag, the root decides first and the host decides second. So the same command runs
unchanged on a box with hardware virtualization and on one without:

| The root and the host | The substrate | The reason |
|---|---|---|
| any root that holds records | what made them | `it made the records under <root>` |
| a root with none, beside a `<root>.xfs` image | Firecracker | `it made the data image <root>.xfs` |
| a root with none, on Linux, `/dev/kvm` opens | Firecracker | `/dev/kvm opens` |
| a root with none, on Linux, no `/dev/kvm` | gVisor | `no /dev/kvm` |
| a root with none, on Linux, `/dev/kvm` will not open | gVisor | `/dev/kvm does not open: <error>` |
| a root with none, on macOS | vz | `macOS runs virtual machines through Virtualization.framework` |

**A root keeps the substrate that made its records.** No other substrate can read them. So when a
daemon upgrades on a host where `/dev/kvm` has since appeared, it keeps running the sandboxes it
already has. A `--provider` that names another substrate is refused before the daemon touches the
root, and the refusal names both substrates. The records, or the data image, name the substrate to
pass instead.

**A root leaves room for the sockets under it.** A unix socket path holds at most 107 bytes on Linux
and 103 on macOS. A vz VM's sockets sit under `<root>/sandboxes/<id>/`. A Firecracker vmm's sockets
sit in its jail, `<root>/jail/firecracker/<id>/root/`. So at start the daemon refuses a root longer
than 51 bytes for Firecracker, 58 for vz, 86 for gVisor, or 96 for Sysbox and runc. gVisor's longest
socket is the one a port forward uses, under `<root>/exec/`. The refusal names the longest root that
fits (SHARD-358, SHARD-306).

**A daemon upgrade keeps the output of a running microVM, and a downgrade does not.** A guest booted
before the logs protocol names no version in its state and sends raw output. A newer daemon lands
every byte of that output as it comes, with no resume. A newer guest under an older daemon is
unsupported. That daemon lands the guest's opening offsets as output and never answers them, so no
output follows.

**An unmounted data image still names Firecracker.** Only Firecracker puts an xfs image beside a
root, and every record lives inside that image. So a root whose image is not mounted looks empty
from outside. The image itself is what marks the root as Firecracker's. The daemon then mounts the
image back, and the records return. Without this rule, a host that lost `/dev/kvm` would start fresh
over the mountpoint and hide the records.

**The probe opens `/dev/kvm` instead of calling stat on it.** A node that this daemon cannot open
runs no microVM. So when the node is present but unusable, the pick stays at gVisor instead of every
create failing.

**Sysbox and runc are never picked for a host.** Sysbox is single-tenant, because its sandboxes
share one host uid range and the host kernel, and runc is a plain container on the host kernel. Only
`--provider`, or a root they already made records under, can name either one.

`shard info` prints the substrate and the reason. It takes only `--format`, and it asks the host and
the root instead of the socket. So it answers before a daemon exists, and it says what a daemon
started now with no `--provider` would run. `shard daemon status` says what the daemon that is
already up runs on. The two differ when that daemon was started with `--provider`.

```
$ shard info
FIELD      VALUE
provider   firecracker
reason     /dev/kvm opens
```

### systemd is not a sandbox's init

**systemd cannot run as a sandbox's PID 1, on any provider.** `shard-init` is PID 1 in every
sandbox and starts each process `shard run` names as its child (`cmd/shard-init` uses `ForkExec`), so
no process of the image is ever PID 1. The image's own ENTRYPOINT and CMD never run, and after
`shard create` `shard-init` runs alone. systemd refuses the system-manager role when it is not PID 1. It prints
"Explicit --user argument required to run as user manager." and exits. `systemctl is-system-running`
then reports `offline`, and the record stays `running` because a sandbox outlives its processes.
The limit is not specific to Sysbox. It holds on gVisor and Firecracker too, because `shard-init` is
PID 1 in every sandbox. Docker inside a sandbox is unaffected. It works end to end on Sysbox, and on
`vz`, where `dockerd` runs as a named process in a VM (SHARD-247, `docs/provider-vz.md`). To run
systemd, run it inside a Docker container that the sandbox starts. It cannot be the sandbox's own
init.

### What Sysbox does not do

**Sysbox has no pause, no resume and no fork.** `sysbox-runc` dropped upstream `runc`'s
`checkpoint` and `restore` (nestybox/sysbox#715, open since 2023), so there is no memory image to
take. The provider claims `{Pause: false, Resume: false, Fork: false}`, and each verb refuses by
name, for example `provider sysbox does not support pause on this host; use a server that supports pause`. Nothing is emulated. A
`pause` on Sysbox is a refusal and not a stop, and the sandbox keeps running. `snapshot create`
still works, because it copies files and needs no memory image.

**Sysbox CE is single-tenant.** Each sandbox has its own namespaces, including its own user and
network namespaces, but every sandbox **shares one host uid range and the host kernel**. Sysbox CE
maps every container to the same range, `0 165536 65536`. Exclusive ranges were a Sysbox EE feature,
and EE is gone. So a root process that escapes one sandbox's namespaces has the host uid of root in
every other sandbox, and host file ownership does not keep it out of their files. Run one tenant per
Sysbox host, and do not place two customers' sandboxes on one. shard pins that same mapping on the
user namespace that owns each sandbox's netns (`services/provider/sysbox.Userns`). That is why the
guest holds `CAP_NET_ADMIN` over its own interface and nothing else. The upstream fix is an
exclusive-range allocator in `sysbox-mgr`, and this limit stands until it lands.

**A Sysbox guest gets no kernel keyring.** The keyring quota is per host uid, and every Sysbox guest
root is host uid 165536. So one guest that filled the quota would make every later create fail
(SHARD-367). Each bundle carries a seccomp filter that answers `add_key`, `keyctl` and
`request_key` with `ENOSYS`, and `sysbox-runc create` runs with `--no-new-keyring`. The filter is a
deny-list, because `sysbox-runc` rewrites an allow-list to admit those three calls again. It
answers `ENOSYS` and not `EPERM` because `runc` inside the guest skips its session keyring on
`ENOSYS`, so nested Docker still starts.

**Sysbox does not verify the exit codes of a sandbox's processes.** `shard-init` reports its process
table on its fd 0, which the host holds. It also clears its dumpable flag, which puts `/proc/1/fd` out of the
guest's reach. On gVisor that protection holds. The sentry enforces the capability set the bundle
grants, which has no `CAP_SYS_PTRACE`, so a guest write to `/proc/1/fd/0` fails with `EACCES`.
`sysbox-runc` gives guest root the full capability set whatever the bundle lists, `CAP_SYS_PTRACE`
included. So guest root controls PID 1 and every process it supervises. It can write a forged record, drive the
exit value or pick the signal, and a background write after the real exit makes `ps` report
the forged code. No channel on Sysbox is readable by the host and unwritable by the guest, so no
mechanism can fix this. The exit codes of a Sysbox sandbox's processes are what its root attests,
and on a single-tenant host that is your own code. The channel is a memfd of 4 KiB, sealed against growing
and shrinking, so no guest write can fill the host's disk or memory. After a restart the daemon
finds the channel again through fd 0 of PID 1, confirmed in the sandbox cgroup. It takes the channel
only while it is a regular file of 4 KiB with its seals and the inode that create recorded.
`inspect` names anything else as `exit channel replaced`. A stop copies the record before it
returns. If PID 1 dies while the daemon is down, or the daemon dies inside the stop that ended PID 1,
the process table it last wrote is lost with it. Firecracker verifies the exit code behind the VM boundary
the way gVisor does behind the sentry.

**Sysbox runs where `sysbox-runc` runs.** It needs root, the Sysbox package installed on the host,
and a kernel that Sysbox supports. Setup, its check or repair and its upgrade refuse a `sysbox-runc` older than 0.7.2, whose volume sync
lets a sandbox write host files (CVE-2026-138002). There is no fallback to gVisor. On a host without `sysbox-runc`,
the daemon answers the reads and refuses every sandbox verb, as it does on a gVisor host without
`runsc`.

**Known issue, seen on host kernel 6.12.107 with Sysbox 0.7.1:** Docker in the sandbox starts, but
every container it runs fails with `error mounting "cgroup" to rootfs at "/sys/fs/cgroup": ...
permission denied`. Kernel 6.12.101 runs them (SHARD-538).

### What runc does not do

**runc isolates nothing.** The guest shares the host kernel, with only namespaces and cgroups
between them, and root in the guest is root on the host. Use it for code you trust, or on a box you
can lose. It is never picked by default, and `--provider runc` is the only way onto it. It has no
pause, no resume and no fork, because shard drives no checkpoint on it. Each verb refuses by name,
for example `provider runc does
not support pause on this host`. It runs where the `runc` package is installed. It needs root, and
there is no fallback to gVisor.

**runc carries Docker's default seccomp profile.** The profile answers the keyring calls with
`EPERM`, and `runc create` runs with `--no-new-keyring`, so a guest spends none of the host's
keyring quota.

**runc carries Docker's AppArmor profile where the module is on.** `shard-default` is Docker's
`docker-default` under a shard name, copied rule for rule from `moby/profiles/apparmor`. Because
the name differs, it never replaces the profile that Docker itself loads on the same host. Every
runc sandbox runs under it. On a host where the module is on but `apparmor_parser` is missing,
every sandbox would run unconfined. So the daemon refuses the runc provider there and names the
`apparmor` package. A host with the module off runs no profile, as Docker does.

## Required verbs against optional verbs

Eighteen verbs are required, beside `Name`. Every substrate must do all of them, and none of them
has a capability flag. They are `CheckResources`, `Create`, `Start`, `Stop`, `Remove`, `Snapshot`,
`Exec`, `Signal`, `HangUp`, `CanHangUp`, `StartProcess`, `StopProcess`, `Processes`,
`ProcessLogPath`, `Status`, `HeldLogs`, `AdoptStaging`, and `Capabilities` itself.

`CheckResources` answers whether the substrate can run under a bound before the orchestrator writes
a record, so a refusal leaves nothing in `list`. A VM's memory is real memory, so vz and
Firecracker refuse a memory bound of 0 or under 128 MiB by name, and a `--disk` whose last block
group cannot hold its own metadata. A VM substrate names a `DefaultMemoryMiB` of 512, which the
orchestrator puts in place of a 0 before it asks. So a create with no `--memory` gets 512 MiB and
the record says so, while a create from a snapshot keeps the snapshot's bound. Firecracker also refuses a `--vcpus` above 32 and a `--disk`
under 11 MiB. gVisor refuses a `--memory` from 1 to 63 MiB, because the sentry itself costs about
30 MiB, and takes 0 as unbounded. Sysbox and runc take every bound. `Create` checks its spec again,
so a create from a snapshot or a fork is held to the same rule.

`Snapshot(ctx, sourceID, dir string) error` is required because it needs nothing a substrate may
lack. It copies the files that a stopped sandbox kept into `dir`, and a later `Create` reads them
back as its seed, under a new id and a new network. It writes nothing of the source, and of the
source it reads only the status and the state directory. Every provider refuses a live source, and
a paused one counts as live, with `stop it first`. gVisor, runc and Sysbox also refuse a source
whose rootfs is still mounted. They copy the writable layer and `/tmp` with `cp -a`, which copies a
symlink as a link and never follows it out of the tree. Firecracker reflinks `overlay.raw`, and
`vz` makes an APFS clone of `disk.img`, so the copy shares the source's blocks. A Firecracker root
always reflinks, because the daemon refuses or provisions any other root at its start.

Four verbs are optional: `Pause`, `Resume`, `Fork` and `DialPort`, which carries a `shard port`
forward and which every substrate has today. `Capabilities` reports one boolean per optional verb,
plus one for swap and one for a disk that grows, and it is the only place where one substrate may
differ from another. `fork` takes a running source and refuses any other state. It freezes the
source for a moment, captures its memory and files, lets the same runtime run on, and restores the
new sandbox from that capture, never from an older checkpoint (SHARD-457). gVisor, Firecracker and
`vz` fork this way.

### What vz does and does not do

`vz` is the substrate `shard daemon` picks on a Mac when `--provider` is empty, and it is refused by
name anywhere else. Each sandbox is one Virtualization.framework VM. The VM boots shard's own kernel
for the Mac's arch over an APFS clone of the image's ext4 disk. `services/kernel` fetches the kernel
release once under the root, and `SHARD_KERNEL` and `SHARD_KERNEL_SHA256` override it. One
`shard-vz-shim` holds each VM. `make build-darwin` embeds the shim, and the daemon signs a copy of
it under `<root>/vz`. That build also embeds the static linux `shard-init` for this Mac's arch, and
the daemon installs it under `<root>/vz` as the initrd's `/init`. A `go build` alone has neither,
and the first sandbox says so. `SHARD_INIT_PATH` names a guest `shard-init` of your own instead.
`--memory` is a hard cap, and a create with none gets 512 MiB. There is no bridge. The daemon
leases each guest an address from the pool and terminates its frames in a userspace stack that
answers for the gateway alone. It serves the proxy and the resolver on that stack. The stack's own
NAT table sends a guest's port 80 and 443 to the proxy wherever the guest dialed them, as the host
chains do on Linux. Every other TCP or UDP flow is judged by the same compiled chains that the host
ruleset is built from, so a policy means the same on both hosts (SHARD-246). The stack drops a
refused flow and writes it to the sandbox's egress log, which `docs/provider-vz.md` covers. `pause`
and `resume` are one VZ save and a restore, which macOS 14 added on Apple silicon. `fork` is a save
of the running source into the fork's own directory, a restore of it as the fork, and the source
running on in the same shim (SHARD-463). On 13, and on an Intel Mac, all three refuse by name. Every
restore of one save wakes with the same guest crng key. So each `resume` sends the guest 32 bytes of
host entropy, and `shard-init` rekeys from them before the verb returns (SHARD-293). The guest's
processes are still frozen from the pause when the seed lands, and they thaw only after it, so no
copy reads a `/dev/urandom` byte of the saved key (SHARD-310). Apple documents a restore that fails
when the save does not fit the configuration, and promises nothing across macOS releases. So `pause`
writes the macOS version and build, the arch and the chip into `checkpoint.json`, and `resume`
refuses any change as `checkpoint_incompatible` before it touches the save, as Firecracker does
below. Where a cut pause left a newer complete save staged beside the last one, the check reads the
save the resume would load and installs it only once that save passes. The three resource bounds below hold
on the container substrates. `vz` has no host cgroup, and `firecracker` has one for memory only, so
each section says what the VM does instead.

### What Firecracker does and does not do

`firecracker` is `--provider firecracker`. It runs on a Linux host with `/dev/kvm` and with the
`firecracker` and `jailer` binaries on PATH. Each sandbox is one `firecracker` process, driven over
its API socket in its jail. Each boots shard's kernel for the host's arch from the parts the section
below describes: the image's EROFS file read-only, the sandbox's `overlay.raw`, and an initrd of the
static `shard-init` at `SHARD_INIT_PATH`, which the daemon writes once under `<root>/firecracker`.
`services/kernel` fetches the kernel release once under the root, and `SHARD_KERNEL` and
`SHARD_KERNEL_SHA256` override it. The host needs `erofs-utils` for the pull. The host speaks to
the guest over vsock alone, through the socket that firecracker proxies it on, so `exec`, `logs`
and the exit arrive the way they do on `vz`. The vmm has no stop of its own. A stop tells
`shard-init` to end its processes and reboot, because a reboot is the one guest exit that makes
firecracker end its process (a power off leaves it running). Before the reboot `shard-init` syncs
and freezes the root, so a clean stop leaves a disk with no journal to replay. A forced stop does
not freeze. When the grace runs out, 30 s unless the sandbox or the stop names another, the stop kills the process. A guest that the host can no longer reach over vsock is still a running VM.
`inspect` says so, and `stop` kills it without waiting out a grace that the guest could not hear. A
daemon restart adopts a running vmm by its socket. It also resumes a vmm that an interrupted `pause`
left paused, because that stopped guest would answer no handshake. A vmm that does not answer that
adopt within 4 s reads `unresponsive` with its pid. It keeps running, because a thawed vmm gives
back the same VM (SHARD-392). A vmm that the daemon holds reads `unresponsive` the same way when it
misses a probe of 4 s, and a later answer reads `running` again (SHARD-439). A create with no
`--memory` gets 512 MiB, and 128 MiB is the least a guest boots with. The guest's network is a veth
on the same bridge that the other substrates use. Its host end is named `shardv<n>`, and it is a
port under the same host rules. The anti-spoof pair, the IPv6 drop and the egress chain key on that
name. The proxy redirect keys on the leased address, and the private floor keys on the bridge. So a
policy reads and logs the same on every substrate. The other end of the veth is in the sandbox's own
namespace. There a bridge with no address joins it to a tap that is also named `shardv<n>`, so the
vmm shares no network namespace with the host (SHARD-431). The vmm opens the tap as the guest's
`eth0`, with a MAC derived from the lease. Once the guest is up, and before any process runs,
`shard-init` takes the address, the gateway and the resolver over vsock. The next start after a stop
leases the same address and builds the namespace and the tap again for the new vmm. `remove` releases
both.

The daemon spawns every vmm through Firecracker's `jailer`, and never as root (SHARD-306). Each
sandbox gets a uid of its own, and a gid with the same value, from 0x70000000 to 0x7FFDFFFF
(1879048192 to 2147352575). That range is clear of Sysbox, the `/etc/subuid` defaults and the
systemd ranges. A counter in `<root>/firecracker/next-uid` hands out each uid once. A restart and a
resume keep the uid, and a create from a snapshot gets a new one. The jailer puts itself in the
sandbox's cgroup and network namespace. It then starts the vmm in new pid and mount namespaces,
chrooted into `<root>/jail/firecracker/<id>/root`, with no capability and under its seccomp filter.
On a fresh boot, the jail holds the kernel, the initrd and the image. On a restore, the checkpoint's
state and memory replace the kernel and the initrd. Each of these is a reflinked copy that only the
uid can read. The overlay is a hard link that the uid can write, so the guest writes where
`snapshot create` and `pause` read. The tap goes to the uid too, so the vmm can open it with no
capability. Every spawn gets a fresh jail, and every end of a vmm removes it. The jailer makes
`/dev/kvm` in the jail and runs the vmm from there, so at start the daemon refuses a root on a
`nodev` or `noexec` mount. The jailer gets no `--resource-limit`. Its default of 2048 open files outlasts the vsock muxer's cap of 1023
connections, and those connections are the one count of descriptors that a sandbox grows. A vmm that
a daemon spawned before the jail existed is still adopted at its socket in the state directory, and
its next start jails it. A vmm from before SHARD-431 keeps its host tap until its stop, and its next
start or resume joins a namespace.

`pause` freezes the guest and stops the vCPUs. It writes the vmm's state and the guest's memory into
the checkpoint directory, `<root>/checkpoints/<id>`, beside a reflinked copy of `overlay.raw`. It
then marks the checkpoint complete and ends the vmm. It stages all of that beside the checkpoint
that the directory already holds, and swaps the two in one step, so no interruption leaves the
sandbox with neither. The record stays, so `inspect` reports the sandbox stopped, and the checkpoint
is what brings it back. `resume` loads that checkpoint into a fresh vmm, over its own reflinked copy
of the overlay and a reflinked copy of the memory file in its jail, and it does not consume the
checkpoint. Firecracker maps the memory private, so the vmm never writes to that copy. `fork` builds
on this restore (SHARD-462). It freezes and stops the running source as `pause` does, writes the
same capture into the fork's own directory, and runs the source on in the same vmm. The fork loads
that capture, and the capture then goes. Every load wakes the guest clock at the time of its save.
The load moves only kvm-clock, and the guest kernel reads tsc, so the reseed below also carries the
host's wall clock, and `shard-init` sets the guest's to it before any process runs again
(SHARD-776). Every load of one checkpoint also wakes with the same guest crng key, and the kernel
has no vmgenid driver. So each `resume` sends the guest 32 bytes of host entropy, and `shard-init`
rekeys from them before the verb returns (SHARD-266). A restore keeps a marker until the seed lands. If the daemon is
interrupted in between, it reseeds the guest it adopts, and it ends a guest that refuses the reseed
or the thaw. No guest process draws from the saved key in between, because the checkpoint holds the
guest frozen. `pause` has `shard-init` freeze the sandbox cgroup and then the root's writes before
it stops the vCPUs, and every restore reseeds the guest before it thaws it (SHARD-409). The root is
an overlay, which takes no `FIFREEZE`, so the freeze holds its ext4 upper disk instead. A guest that
cannot freeze refuses the pause, and the VM runs on. The thaw paths are the ones that
`docs/provider-vz.md` lists for `vz`: a failed pause, a daemon interrupted between the freeze and
the checkpoint, and a control connection that dropped with the freeze's answer. A daemon interrupted
inside a fork's capture leaves a marker beside the source, so the next daemon resumes and thaws the
source, and never ends it as it ends a pause interrupted after its install. A VM booted by an older
shard runs a `shard-init` whose freeze cannot reach the upper disk. Its state says so, and the pause
is refused before any freeze, with an error that says to restart the sandbox first.

The capture resets every vsock stream of the guest. So the daemon dials the source's control
and logs streams again after a fork, and thaws the guest over the new control stream (SHARD-462). An
`exec` that runs across the capture loses its stream. It fails with an error that names the verb,
and its command runs on in the sandbox with no reader. An `exec` that starts while the freeze holds
is refused with `a fork holds the sandbox frozen, and nothing starts in it until that ends: run the
command again`. Nothing queues it, so the caller runs it again once the verb returns. A restart of
a process waits out the freeze.
If the guest takes no new control stream within 30 s, the fork fails with an error that says the
source stays frozen. `stop` and `remove` of that source still work, the daemon dials on until the guest
answers and thaws it, and the next daemon start thaws it from the capture marker.

A `pause` takes a Firecracker Diff snapshot, which writes only the pages that the guest wrote since
the vmm booted or loaded (SHARD-450, SHARD-451, SHARD-458). Every boot and every load turns on
firecracker's dirty-page log, and each snapshot reads and clears it. After a boot, the pages that
the guest never wrote stay holes in a sparse file, and a hole reads as zero. After a restore, shard
first reflinks the memory that the vmm loaded to the snapshot path, and firecracker merges the Diff
into that copy, never into the file that it maps. So a pause reads nothing back from the old
snapshot, and a page that the guest only read is not written again. The log is whole only for a vmm
that this daemon booted or loaded and has not snapshotted since. A vmm that a restarted daemon
adopted, or one whose last pause failed at or after its snapshot, takes a Full snapshot over no
copy, and the pause after its next resume is a Diff again. A fork's capture reads and clears the
source's log as well, so the source's next pause takes a Full. A pause still refuses a vmm whose cgroup
it cannot hold at `memory.swap.max` 0, and names the cgroup; every boot sets that value. Only
firecracker 1.13.0 and newer turn the log on at a load, so the daemon refuses an older
`firecracker` and names its version. The check runs when the daemon first builds the provider. Over
an empty root that is the first verb that needs it, so that verb gets the refusal. Over a root that
holds a record, the reconcile at the start builds it, so the daemon refuses to start and never
listens. Diff snapshots are a developer preview in Firecracker, so an upgrade of the binary must pass
the memory-integrity kit of SHARD-450 again before it ships.

Two more limits apply. The data dir must be able to clone a file by sharing its blocks, because
`pause` on this provider needs that, as [the data directory](https://useshards.com/docs/guides/kvm/#the-data-directory) covers. The daemon probes its root and puts
a loopback XFS under a root that cannot, so no `pause` ever fails halfway for that reason. The other
limit is that the vmm's state names each drive by its path in the jail, so a load opens the
sandbox's own `overlay.raw`. A checkpoint taken before the jail existed names host paths instead, and
`resume` refuses it. To recover, start the sandbox and pause it again.

Shard resumes a checkpoint only under the Firecracker version and on the host that wrote it. That
exact match is shard's policy, not a Firecracker rule. Firecracker versions its snapshot data format
apart from its own releases and checks only that format on a load
(`docs/snapshotting/versioning.md`), so it guarantees no range of releases that a checkpoint is safe
across. A load across host kernels is unstable, and one across CPU models is not supported unless
the CPU features the guest sees are the same (`docs/snapshotting/snapshot-support.md`). So `pause`
writes into `checkpoint.json` the version the vmm answers on `GET /`, the host kernel release, the
arch, and the CPU model and flags from `/proc/cpuinfo`. `resume` compares them with the version of
the daemon's copy of the binary, the one every jail runs, and with the host. It does so before the
orchestrator builds the network again and before the provider touches anything, and any difference is a `models.CheckpointIncompatibleError`,
which the API answers as 409 `checkpoint_incompatible` naming each change. The sandbox stays paused,
and a `stop` and a `start` boot a fresh vmm over its own `overlay.raw`, which holds the files of the
pause. The record names the vmm's version, not the binary's, because a vmm adopted across a daemon
restart keeps the binary it was spawned from. A checkpoint from before the record, and a fork's
capture, carry none and load as before, with no read of the host. Refusing them would strand every
paused sandbox on an upgrade of shard alone, which changes neither Firecracker nor the kernel, and a
format Firecracker cannot read still fails the load itself.

Every writable drive runs with the cache type `Writeback`, so a guest `fsync` returns only once the
vmm has flushed the data to the host disk. The firecracker default, `Unsafe`, drops the flush. The
read-only EROFS base keeps the default. The vmm fixes the cache type when it boots, and a checkpoint
keeps the type that its vmm ran with. So a sandbox created before the release that set this cache
type, and any checkpoint taken before it, keep `Unsafe`. A daemon restart adopts the running vmm as
it is, and a `resume` of such a checkpoint loads its saved drive. A `stop` and a `start` boot a
fresh vmm with `Writeback`, which gives that sandbox a durable `fsync`. The daemon never stops a
sandbox to make that switch.

A create from a snapshot on Firecracker or `vz` clones the snapshot's disk. A larger `--disk` grows
the clone and its ext4 to the new bound before the boot, and a smaller one is refused before the
record exists, as a disk only grows (SHARD-476). The grow needs a journal with nothing to replay,
which only the freeze of a clean stop leaves. A snapshot of a sandbox that a forced stop ended
cannot grow. To make a clean snapshot, start the source sandbox and end each of its processes with
`shard kill`. Then run `shard stop` and snapshot it again. `shard stop` has no `--force` flag: it
forces the stop when a process does not exit within its grace, and `--grace 0s` forces it at once.
A guest mount can take the metadata room that a larger disk needs, and then the refusal
names the largest `--disk` that still grows.

`scripts/e2e-fc.sh`, behind `make e2e-firecracker`, drives the whole lifecycle on this provider. It
starts the daemon over a root that it turns into an XFS image, and runs `create` with `--memory`. It
checks the vmm's jail, uid and seccomp filter, its host cgroup and its bounds, then `run`, `ps`,
`logs`, `exec`, a process that exits under `run --attach` and one that `kill` ends. One guest
outgrows its memory and stops with its reason, and the daemon starts it again over its kept files
with its process. The run then checks the policy and the proxy on the vmm's link, a daemon restart
that adopts the vmm, and a vmm lost while the daemon was down. After that come a live `fork`,
`pause`, `resume`, a `resume` refused under another Firecracker version and the `stop` and `start`
after it, `stop` with the cgroup kept empty, a snapshot by reflink, two sandboxes from it, a smaller
`--disk` refused by name, a larger one that the guest sees grown, `start` back into that cgroup, and
`remove`. The last check is a host with no link, no namespace, no vmm, no jail, no cgroup, no image
and no fstab line left. It runs on demand only. It needs `/dev/kvm`, which no CI runner and no cloud
devbox has, so CI, `make check`, `make e2e` and `make devbox-e2e` never call it. To run it, rent a
bare-metal KVM box, run `sudo make e2e-firecracker` there with `erofs-utils`, `xfsprogs`,
`firecracker`, `jailer` and Go on it, and destroy the box. `SHARD_KERNEL` and `SHARD_KERNEL_SHA256`
point the run at a kernel on the box. When they are unset, the daemon fetches the release.

The guest reaches the resolver and the proxy on the bridge address, which a rented box with `ufw`
on drops in `INPUT`. The daemon lets the bridge through `ufw` and `firewalld` itself, so the suite
needs no firewall step, and its teardown drops those rules with the bridge.

`SHARD_ROOT` is where a run keeps its state, `/var/lib/shard-fc-e2e` by default. The daemon mounts
the XFS image over it. The image takes half the free space of the disk under the root, at most
100 GiB, so that disk needs 20 GiB free. `MEMORY` is the `--memory` of every create in MiB, 256 by
default. The run deletes its root and the image beside it. So it refuses a `SHARD_ROOT` that already
holds files, unless the marker file `<root>.e2e-owned` names that root as one of its own. Point it
at an empty or absent path.

The bridge `shard0` and the nft tables `inet shard` and `bridge shard` are host-wide. They form one
set for the whole box, not one per root. So the teardown drops all three, and the last step proves
they are gone. Two runs on one box therefore collide over them. Run this suite and any other e2e on
the same box one at a time. The run refuses to start while any `shard` daemon is on the box,
because the teardown would take that daemon's bridge and policy with it.

## Refuse, never downgrade

A provider that cannot do an optional verb returns `models.Unsupported(provider, verb)`. That error
names both the provider and the verb, and it unwraps to `models.ErrUnsupported`. The daemon asks
`Capabilities` first and refuses before it holds or claims anything, so the provider's own refusal
is the last line of defence. A provider never falls back to a weaker mechanism, and it never returns
a nil error after doing something else.

The sentinel is reserved for that one meaning. A missing kernel feature on a developer Mac is not a
refused verb, so `bundle`'s overlay stub and `netns.ErrNotLinux` are plain errors.

`Capabilities` is computed once, in the constructor, so the method is a cheap getter. A probe that
needed a context and an error would be a fourth thing to get wrong.

## Setuid binaries

A setuid binary such as `sudo`, or a file capability, gains privileges in a sandbox as the image sets
it up, as Docker allows by default. Nothing turns this off, and no flag, field or setting exists for
it. What still caps the gain differs by substrate:

| Substrate | Why the gain works | What still caps it |
| --- | --- | --- |
| gVisor | the bundle leaves `noNewPrivileges` off, and every runsc call passes `--allow-suid`, without which the sentry ignores every setuid bit | the bundle's bounding set, runc's defaults, which the sentry enforces |
| runc | the bundle leaves `noNewPrivileges` off | the same bounding set, Docker's seccomp profile and, where the host enables it, Docker's AppArmor profile |
| Sysbox | the bundle leaves `noNewPrivileges` off | guest root already holds every capability in its user namespace, which maps to no host root |
| Firecracker, vz | `shard-init` never sets `no_new_privs` | the guest kernel: root in the VM is not root on the host |

A `shard-init` from an earlier release never set `no_new_privs` either, so a VM needs no restart.
A gVisor, runc or Sysbox sandbox that an earlier release created keeps `noNewPrivileges` in its
bundle's `config.json` until its next start, and on gVisor its sentry runs without `--allow-suid`
until then. `Start` drops the flag before it makes the container again. The conformance cases
`ASetuidBinaryRunsAsItsOwner` and `ARestartDropsTheNoNewPrivilegesOfAnEarlierBundle` hold every
substrate to this.

The daemon passes `--allow-suid` on every runsc call, which runsc has taken since
`release-20251006.0`. An older runsc refuses every call, `state` and `stop` among them. `shard setup`
refuses one it finds before it installs or upgrades anything, but an upgrade run from an older CLI
never checks. So the daemon checks too, when it builds the gVisor provider: it refuses to start with
sandboxes on an older runsc, and on an empty root the first verb that needs the provider fails. Its
log names the runsc and the release to install.

## What a memory bound means

`--memory` bounds a sandbox on every substrate. Past the bound the whole sandbox dies, and not just
one process inside it. On gVisor that point is a ceiling above the bound, as the next paragraph
says. The record then says `stopped` with its reason, and the daemon starts the sandbox again on
its own over the files it kept. The first start runs on the next liveness tick. A kill within
10 minutes of a start waits 10 s for the next one, doubling up to 5 minutes, so a sandbox that runs
out of memory at boot never loops hot. A stop or a remove calls off a start still owed.
`create` refuses by name a bound above the host's total memory (`MemTotal`
on Linux, `hw.memsize` on a Mac). Such a bound never binds, because the host OOM killer acts first.
A bound of the host's whole memory is still accepted, so leaving room for the host is the operator's
call.

gVisor sets `memory.oom.group=1` and `memory.swap.max=0` on the host cgroup, and Sysbox and runc set
the same pair. The sentry holds the guest's memory in one host process, so gVisor also sets
`memory.high` to the bound plus 32 MiB for the sentry, and `memory.max` 32 MiB above that. A guest
at its bound is throttled, and only a guest past the ceiling dies. `sysbox-runc` and `runc` apply
`memory.max` from the bundle but neither of the two knobs. Without them the OOM killer would take
one guest process, the sandbox would live on, and the record would never say it ran out of memory.
On `vz` the bound is the VM's memory, and `shard-init` puts the same pair on a cgroup inside the
guest. There `memory.max` is the VM's memory less 32 MB of headroom for the kernel and `shard-init`
itself, with `memory.oom.group=1` and `memory.swap.max` at the size of the swap file, as the next
section says. `shard-init` unshares a cgroup namespace
rooted at that cgroup, then moves itself to a sibling, `init`. That way a pause can freeze every
guest process and leave the supervisor free to answer. Each process the supervisor starts is born
into the bounded cgroup by `CLONE_INTO_CGROUP`. So everything a guest starts, a Docker daemon and
its containers included, lands under the bound. The kernel never picks the global init, so
`shard-init` survives the killer with no `oom_score_adj` exemption, and a child has none to
inherit. When the killer takes the group, `shard-init` reads
`memory.events.local` and reports the kill over vsock instead of an exit. The VM's own killer
can run first, when the kernel grows past the headroom. It takes the same group, and the file
counts it under `oom_kill` with `oom` still 0, so `shard-init` reads either count as the kill. The guest then holds
that state and does not power off on its own. The host writes the `oom` marker first, and only then
sends the stop. So a daemon that dies between the report and the marker finds the kill again in the
state that the next connection replays, and marks it then. Once the marker is down, `Status` says
`OOMKilled`, no process exit lands, and the daemon stops the record with its reason and starts it
again exactly as it does on Linux. A kill that finds no host attached, during a reconnect after a sleep, waits
the same way for that replay. The bound needs room under the headroom, so `vz` refuses a
`--memory` below 128 MiB by name.
On `firecracker` the guest half is the same, down to the marker and the replay, because the guest
runs the same `shard-init`. A host cgroup alone would see nothing, since the vmm holds the guest's
whole memory from the boot and its host footprint stays flat while the guest fills up. The host
adds a cgroup of its own around the vmm, at `/sys/fs/cgroup/shard/<id>`. Its `memory.max` is the
guest's memory, 64 MiB for what firecracker holds beside it and room for file pages, with the same
`memory.oom.group=1` and `memory.swap.max=0`. The vmm joins it between the spawn and the API call
that configures the machine. cgroup v2 charges a process only for the pages it faults after a move,
so a vmm moved in later would leave the guest's memory charged to the parent. That ceiling is for
host safety and is never the trigger. It sits above the guest's whole memory, so the guest's own
killer runs first on every workload, and the daemon hears an OOM instead of a death.

A guest's disk write is charged to the same ceiling while it waits in the host's page cache. A guest
can flush up to its whole memory at once, faster than the disk takes it, so the ceiling holds room
for that: the guest's memory again, and at least 1024 MiB. With only the 64 MiB, the kernel killed a
VM that had touched all its memory and then wrote to its disk. The kernel can take written pages
back whenever the host needs them. A daemon raises the ceiling of every VM an older one started.

On the XFS image the loop device would hold each page a second time. Under the `io` controller that
copy is charged to the sandbox too, and the worker needs it to write the first one out. So every
start of the daemon turns on direct I/O for the image (`LOOP_SET_DIRECT_IO`). A disk with 4 KiB
sectors can refuse it. The daemon then logs a warning, and a heavy writer can still be killed there.

A `pause` or a `fork` writes a file up to the size of the guest's memory, and on the XFS image the
loop device holds the same bytes a second time until they reach the disk. Under the sandbox's own
ceiling those pages made the host kill the vmm. So while the vmm writes the snapshot, with its vCPUs
stopped, it sits in `/sys/fs/cgroup/shard-capture`, and the pages are charged there. The guest's
memory stays charged to the sandbox. Every resume moves the vmm back first, so no guest ever runs
outside its bound. A vmm that cannot move back stays paused and its sandbox reads `unresponsive`:
every later look at it tries the move again, and `stop` and `rm --force` end it without a resume. A
daemon that died inside a capture leaves the vmm there, and the next one moves it before it resumes
it. All captures on the host share this one cgroup, and like the `shard` cgroup it stays on the host,
empty. Its `memory.swap.max` is 0. It has no `memory.max` and no `memory.high`,
because the loop device's worker is charged there too: past a `memory.max` the kernel kills the vmm,
and a `memory.high` slows the one worker that can drain the pages, which stalls the disk of every
sandbox. What bounds the unwritten pages of many captures is the host's own `vm.dirty_ratio`, 20% of
the free memory by default, and the written ones are free for the kernel to take back.

## What a swap file means

`--swap` gives a `vz` or `firecracker` sandbox a swap file on its own disk. A create
that names none gets 2048 MiB, and `--swap 0` means none. At each boot `shard-init` makes
`.shard-swap` at the top of the disk the root writes to, switches it on with `swapon`, and sets
`memory.swap.max` on the bounded cgroup to its size. On Firecracker the file sits on the overlay
disk beside the upper and work directories, so the guest never sees it. On `vz` the guest sees it
as `/.shard-swap`. The memory bound stays. A guest past `--memory` swaps instead of dying, and the
killer takes the group only once the swap is full too.

The file counts against `--disk`, so the guest has that much less room to write, and `create`
refuses a swap that is not smaller than the disk. A clean stop swaps the file off and removes it,
so a snapshot never copies it. It kills every process and drops each tmpfs and System V shared
memory segment first, because swapoff reads what is left back into memory, and a VM that cannot
hold it panics. A forced stop leaves it, and the next boot removes it before it makes
a new one. A pause and a fork keep it, because the saved memory names pages that sit in it.

gVisor, Sysbox and runc run on the host kernel, which a sandbox cannot `swapon`. They report no
swap in `Capabilities`, keep `memory.swap.max=0`, and the daemon refuses a `--swap` above 0 on them
by name. The host cgroup around a Firecracker vmm keeps `memory.swap.max=0` as well, because the
guest swaps to its own disk and never to the host's.

## What a cpu bound means

`--vcpus` bounds a sandbox to a share of the host CPUs, the same way on every substrate. `--vcpus 0`,
the default, sets no bound. `cpu.max` stays `max`, and the sandbox runs on every host CPU. A
positive `N` caps it at `N` CPUs of run time, as a `cpu.max` quota of `N * 100000` over a `100000`
period. `shard create` refuses a negative value with an error, because a bound below zero is not a
way to write unbounded. It refuses by name a value above the CPUs the daemon may run on, because
such a quota never binds, and a large enough one overflows to no bound at all. It refuses a fraction
such as `0.5` with an error that names it, because a VM gets whole CPUs and a rounded bound is not
the one that was asked for. On `vz` the count is the VM's virtual CPUs and not a quota. `--vcpus 0`
gives the VM one virtual CPU per host CPU, held inside the framework's ceiling. A positive `N` gives
it `N`, and a value outside the host's range is refused.
On `firecracker` the count is also the VM's virtual CPUs, with no `cpu.max`. `--vcpus 0` gives one
per host CPU, up to 32, and a value above 32 is refused.

## What the pids bound means

Every sandbox cgroup holds at most `4096` processes. Unlike the memory and cpu bounds, this bound is
never off and cannot be adjusted. There is no flag and no field. `pids.max` is written at create and
again on every launch, so a sandbox created before the bound existed is capped when it runs again.
`4096` leaves headroom for systemd, Docker and nested containers, yet stops a fork bomb far below
the host PID count. The bound is fixed because on Sysbox a guest process is a host process, so an
unbounded fork bomb in one sandbox takes the host down. On gVisor the bomb stays in the sentry and
hits `memory.max` first, but the same bound applies. On `vz` and `firecracker` there is no bound. A
guest process is a process inside the VM, so a fork bomb stays there and hits the VM's memory, and
the host is untouched.

## What a disk bound means

`--disk` bounds everything a sandbox can write, on every substrate. The writable layer over the
image, `/tmp` and the supervisor's files under `/.shard` all sit on one ext4 image per sandbox. On
gVisor, Sysbox and runc that image is `disk.img` in the sandbox's state directory, which `mkfs.ext4`
lays down, and the daemon loop-mounts it at `disk/` before the overlay stacks on it. On Firecracker
it is `overlay.raw`, an empty ext4 image that the daemon writes itself. On `vz` it is `disk.img`, an
APFS clone of the image's own disk. The bound is never off. `--disk 0`, the default, means
`10240` MiB, and a positive `N` overrides it. The image is sparse, so an unwritten sandbox costs the
host nothing. It is truncated to the bound, so host usage stops there whatever the guest does.
On gVisor, Sysbox and runc the daemon mounts the image with `discard`, so a block the guest frees
leaves the host file when ext4 next commits its journal, within about 5 seconds. Host usage then
follows what the guest holds, not the most it ever wrote. The daemon's `disk-trim` task also trims
every mounted disk at start and once a minute. That gives back what a disk mounted by an older
daemon already freed, and turns `discard` on for it, with no restart of the sandbox. A disk that is
not mounted, as a stopped gVisor or runc sandbox's, gets the same after its next start. On
Firecracker and `vz` the guest kernel owns the disk, so the host file keeps the most the guest ever
wrote (SHARD-817).
Inside the guest a write past the bound fails with `ENOSPC`, and the sandbox lives on. `df` shows
the bound less what ext4 keeps for itself, and on `vz` and Firecracker less the swap file too.

A stop detaches the disk and a start mounts it again, so the layer survives a stop and the next
start. On Sysbox the disk stays mounted while `sysbox-runc` holds the stopped sandbox, because
`sysbox-mgr` chowns the upper layer back when the container is deleted, at the next start or at
`remove`, and it must find the layer in place. A fork and a create from a snapshot copy the layers into
a disk of their own, and config.json carries the bound for that. A fork keeps the source's bound.
A create from a snapshot takes the snapshot's unless it names `--disk`. The record carries the
resolved bound, so `inspect` shows the value the image enforces instead of a bare `0`.
`shard create` refuses a negative value. On the VM providers it also refuses, before the record
exists, a bound that `ext4.Grow` cannot reach, and it names the nearest sizes that it can reach.
The bounds it cannot reach are anything under 11 MiB on Firecracker, the smallest disk the empty
overlay's journal fits, and `N*128+1` or `N*128+2` MiB on both providers, where the last 128 MiB
block group is too small for its own metadata. On `vz` a bound under the image's own disk fails
after the pull, because only then is that size known (SHARD-280). A gVisor, Sysbox or runc host
needs `mkfs.ext4`, which `e2fsprogs` ships. On Sysbox the directories that `sysbox-runc` backs from
the host, `/var/lib/docker` among them, sit outside the image and so outside the bound.

`shard resize --disk` grows the disk of a stopped sandbox in place. On gVisor, Sysbox and runc it
truncates `disk.img` up, tells the loop device the new size (`LOOP_SET_CAPACITY`, what `losetup -c`
does) and runs `resize2fs` on the mounted ext4. A disk that is down is mounted for the grow and
detached after it. Each step is safe to repeat, so a grow cut halfway completes on the next resize.
On `vz` and Firecracker it grows a clone of the image and renames it over the original. A smaller
bound is refused on every provider, as a disk only grows.

`shard rebuild` moves a sandbox to another image on gVisor, Sysbox and runc. It sets the upper layer
aside on the sandbox's own disk, starts a clean one over the new image, and moves the kept paths over
by rename, so nothing is copied. The record's `rebuild` journal says how far it came: until the
sandbox runs on the new image, a failure or a daemon restart moves everything back, and after that
the old layer is deleted and the disk trimmed. The journal holds the other image too, so an
`image rm` or a prune cannot delete it. A VM provider keeps the layer on a disk that only the guest
mounts, so it refuses the verb.

## What a microVM boots from

A microVM provider, Firecracker first, boots no OCI bundle and no ext4 root disk. It boots a
read-only EROFS image of the pulled image, an `overlay.raw` of its own, and an initrd. The image
service builds the EROFS image once per digest under `images/erofs/<digest>.erofs`, from the same
unpacked tree that the bundle path uses. It runs `mkfs.erofs` at 4 KiB blocks, so an image built on
a 16 KiB-page host mounts in a 4 KiB-page guest. The host needs `erofs-utils`. `overlay.raw` is one
empty ext4 image per sandbox, written in Go and grown to the disk bound. So the bound above holds
the same way, because every write of the sandbox lands on that image and stops there. The initrd is
`shard-init` alone, as `/init` of a newc archive, and it is the same file that the vz provider
boots. The kernel command line hands it `-base` and `-overlay`, the two block devices, and
`-console` for where its stderr goes. `shard-init` mounts the EROFS image read-only and the ext4
disk over it, and lays `upper` and `work` on that disk. It then mounts the overlay as the root,
moves the kernel filesystems across and pivots onto it, exactly as the one-disk `-root` boot does.
It stays PID 1, and the host sends its `setup`, then each `run`, over vsock as it does for the
one-disk boot. Until the first `run`, the guest reports ready and forks nothing. `vz`
keeps its ext4 root disk, and an APFS clone is its overlay. The guest kernel must carry
`CONFIG_EROFS_FS` and `CONFIG_OVERLAY_FS`. Both shipped kernel configs, amd64 and arm64, set both
(SHARD-265). On a guest kernel that lacks the first, the boot fails at the base mount, and the
console log says so.

## What `Status` means

`Status` asks the substrate and reports what it says now. It never reads the shard record, and the
record never answers for it. The two disagree on purpose in these cases:

- A record that says `running` can outlive a `shard` restart, or a sandbox that someone killed by
  hand.
- On gVisor, a sandbox stopped before `shard-init` ran leaves nothing at the substrate. The
  record says `stopped`, and `Status` reports `Exists: false`. vz retains its `vm.json` and reports
  `Exists: true` with `State: stopped`.

`Status.Alive()` is `Exists && State != stopped`. Only `Stop` and `Pause` take a sandbox out of that
state. A gVisor `Pause` that breaks off after its checkpoint began loses the sandbox, because the
sentry exits after any checkpoint, whether the checkpoint was taken or not. The provider returns
`models.LostError`, and the record ends `failed` (SHARD-336). runsc never probes a paused sandbox,
so `Status` reads a paused sandbox whose sentry is gone as `stopped`. `stop` and `remove --force` then
end it. The exit of a process is not a transition. It changes that process's row in the table
`Processes` reads, and the sandbox stays `running`.

## What `Exec` means

`Exec` runs a one-off process in a sandbox that is already running. It is never a named process:
no restart policy covers it, its exit ends nothing, and a signal that ends it never reaches the
sandbox. Only `Stop` ends a sandbox.

It reports the command's own exit code, which `Create` and `Start` do not, and that is what makes
the verb useful. An error means the exec never ran, and an exit code means it did.

An empty `ExecSpec.User` means the sandbox's own user, which is how `docker exec` inherits
it. The supervisor's own process runs as root. So the sandbox's user is recorded as the
`-user uid:gid` in the supervisor's argv, and the provider reads it back from the sandbox.

On runc 1.1.15 and sysbox-runc 0.7.1, runc init opens `/etc/passwd` and `/etc/group` by path on
every exec, so a guest that swaps its own passwd for a FIFO hangs the exec for its 20 s start budget.

A user named in an exec is looked up in the sandbox's own `/etc/passwd` and `/etc/group` at each exec, so
one added a second ago is known. Sysbox is the exception: the lookup there reads the image's layers as the
host mounted them at the start, so a user added in a running sandbox is known by name only after a stop
and a start. Its numeric `uid:gid` works at once.

A lost ssh connection hangs up its command. Runc and Sysbox do that from the host, so it works in every
sandbox. On gVisor, Firecracker and vz the guest's own shard-init does it, and a sandbox that has run
since before an upgrade still has the old one. `CanHangUp` finds that out, and ssh refuses every command
there until the sandbox has been stopped and started. Port forwards work at once.

When an ssh client's reader leaves, as in `ssh ... | head -1`, the command's next write to stdout fails with
a broken pipe, and the command keeps its place among the sandbox's until it ends. On Firecracker and vz the
guest's shard-init breaks its own end of the pipe. On runc and Sysbox the runtime's exec also passes SIGPIPE
to the command itself, so a shell around the writer ends too. On gVisor the write fails without a SIGPIPE,
so a program that ignores write errors runs until its client disconnects.

`ExecSpec` carries `*os.File` instead of `io.Reader`, because a TTY is one pty replica that the
caller allocates on the host, and a pipe cannot be one.

## Who may start or stop a named process

On gVisor, Sysbox and runc the daemon hands each request to PID 1 through a root exec of
`/.shard/init process`, which dials the abstract socket `@shard-init/process`. The sandbox's own
network namespace scopes the name, and PID 1 binds it before it forks anything. PID 1 reads the
caller's uid and pid from `SO_PEERCRED` and the caller's parent from `/proc/<pid>/status`. It takes
a request only from root with no parent in the sandbox's PID namespace. Every process born in the
sandbox has one there, PID 1 at least, so no process the sandbox started can run, stop or replace a
named process, whatever its uid. Only a process the runtime's exec entered from outside has none.
PID 1 holds the caller by a pidfd while it reads it, and refuses a caller that exited meanwhile,
where the kernel gives it one; the last item below says when it does not.
It serves at most 64 callers at once, answers a refused one before reading its request, and keeps
accepting through a failed `accept`, so a guest that floods the socket only delays the host.
The helper clears its dumpable flag before it dials, so a guest process with no `CAP_SYS_PTRACE`
cannot trace it into a request of its own. The gVisor sentry also refuses a trace of any process
that is not the tracer's descendant (Yama scope 1), and no exec descends from a guest process.

Two callers still pass:

- The command of a root `exec` has no parent in the sandbox either. While it runs, it can stop a
  named process and run another under the same name, with an exit code it chooses. Its children
  cannot. An `exec` needs the `exec` scope, the same as `run` and `kill`, so this grants no right
  the caller lacked. But a root `exec` of a command that the sandbox can rewrite gives the sandbox's
  own code that reach. So does a non-root `exec` of such a command, since it can run a setuid-root
  binary under the same pid. When the exit codes of named processes must hold, exec no command that
  the sandbox can rewrite, or use Firecracker or vz. Checking the caller's executable would not
  help: the helper is undumpable, so PID 1, with no `CAP_SYS_PTRACE`, cannot read its
  `/proc/<pid>/exe`, and such a command can exec the helper itself with a request of its own.
- How firmly PID 1 holds the caller depends on the kernel. On Linux 6.5 and later, runc and Sysbox
  take the pidfd the kernel recorded at connect, so a caller that exits at any point is refused.
  gVisor and older Linux keep no such pidfd, so PID 1 opens one by pid at accept. A caller that
  exits, and whose pid a root `exec` takes before PID 1 accepts it, still passes there. A kernel
  or seccomp filter with no `pidfd_open` leaves the caller unpinned: PID 1 reads `/proc` by pid
  alone, and a pid reused at any time before that read passes. The exit codes of named processes
  hold against pid reuse only where PID 1 has a pidfd.

So on gVisor the exit code of a named process is host-verified unless an `exec` runs code that the
sandbox controls. On Sysbox and runc it is guest-attested anyway, as the table says. On vz and
Firecracker no socket in the guest takes a request: the host sends each one on the control
connection, and no exec or named process can reach it.

## Who owns what

- The provider owns the whole layout inside `StateDir`. Nothing outside the provider may name a file
  there.
- The repository owns the record and the directory itself. It removes the directory only after
  `Remove` has dropped every mount inside it.
- The network service owns the namespace, the address and the host interface. `NetworkSpec` is
  allocated before `Create`, so a provider on Linux joins a namespace that it did not build, and it
  never releases one. On `vz` there is no namespace, only the lease. On `firecracker` the namespace
  holds a tap bridged to the veth, and no address. The jailer puts the vmm in the namespace, the vmm
  opens the tap, and the provider addresses the guest with the lease that the spec carries.
- The host is the policy of record. On Linux that is host netfilter. On `vz` it is the daemon's own
  userspace netstack, which every VM packet crosses. Nothing a sandbox can reach may depend on a
  rule that lives inside the sandbox.

A verb that acts on a sandbox names it by its id, as an argument or in the spec, because a sandbox
outlives the `shard daemon` that created it, and the next daemon finds it by that id alone. `Name`,
`Capabilities`, `CheckResources` and `AdoptStaging` act on no sandbox, so they take no id.

## What the conformance suite proves

`services/provider/conformance` is the suite every substrate imports from its own tests. It proves:

- a sandbox runs with no process, outlives the processes it runs, and only `Stop` ends one;
- `Stop` signals first and kills only when the grace runs out, against a process that ignores
  SIGTERM and against one that does not;
- `Stop` returns as soon as every process that exits on SIGTERM is gone, and never waits out the
  default 30 s grace (SHARD-460);
- `Stop` is idempotent, ends a sandbox that never started, and survives a `Remove`;
- `Remove` force-ends a running sandbox;
- `Status` after `Create`, and `Status` on an id the substrate never held;
- a second `Create` over a used state directory holds no process of the first;
- shard-init starts a process again under its restart policy, and two processes run side by side
  with a log each;
- `StopProcess` gives one process its grace and leaves the others running, and with no grace it
  kills at once;
- `StartProcess` refuses a name that still runs, a command that is not there, and a sandbox that is
  stopped, and a process gets its own env and workdir;
- `Exec` returns the command's own exit code, and two execs share one sandbox;
- `Exec` applies its own env and workdir, and a cancelled exec leaves the sandbox running;
- `Exec` refuses an id the substrate never held, and a sandbox that is stopped, naming both the
  sandbox and its state;
- `Snapshot` holds what a stopped source kept after the source is removed, and two sandboxes
  seeded from it read that file and share nothing with each other;
- `Snapshot` keeps a guest symlink to a host path as a link, and never copies the host file;
- `Snapshot` refuses a source that is running, naming both the sandbox and its state;
- a setuid binary runs as its owner, and a restart drops the `noNewPrivileges` of an older bundle;
- a second provider over the same state adopts a running sandbox, and its processes keep logging;
- `DialPort` carries bytes both ways, and a forward outlives a stop and a start;
- `Capabilities` and the verbs agree, and every refusal names the provider and the verb.

Every substrate runs it from its own `*_integration_test.go` under `make itest`. On Sysbox and runc
every pause, resume and fork case ends at the refusal, and the suite skips the rest of that verb. So
the suite proves the refuse path there. It proves the checkpoint path on gVisor, on `vz` and on
Firecracker.
`vzvm_integration_test.go` runs the suite on real VMs on an Apple silicon Mac, and
`firecracker_integration_test.go` runs it on real microVMs on a host with `/dev/kvm`. The suite
forks one running source several times, and proves that the source runs on with its pid and its
files after each fork (SHARD-457).

Beyond the port forward, it proves nothing about the network. Every provider on Linux joins a
namespace that the network service built, and `vz` joins none, so there is nothing to generalize
yet.

It does not prove that systemd runs as a sandbox's own init, because no substrate allows it.
`shard-init` is PID 1 on every provider, and systemd refuses the system-manager role when it is not
PID 1. The suite has no systemd case to skip, because the design forbids the case and leaves nothing
to test.
