package bundle

import (
	"fmt"
	"path"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/supervisor"
)

// defaultPath is what the OCI image spec says to use when the image config sets no PATH.
const defaultPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// defaultNoFile is the runc default. A sandbox that needs more says so, once a ticket owns rlimits.
const defaultNoFile = 1024

// rootfsAnnotation is where config.json keeps the image tree the overlay stacks over.
const rootfsAnnotation = "dev.shard.rootfs"

// userAnnotation and groupsAnnotation keep the uid:gid and the supplementary set the sandbox's processes and execs drop to.
const (
	userAnnotation   = "dev.shard.user"
	groupsAnnotation = "dev.shard.groups"
	// userNameAnnotation is the user as create or the image named it, absent on a bundle older than rebuild.
	userNameAnnotation = "dev.shard.user-name"
)

// cpuFeaturesAnnotation caps what CPUID shows the guest, and runsc reads the names /proc/cpuinfo uses.
const cpuFeaturesAnnotation = "dev.gvisor.internal.cpufeatures"

// cpuFeatures is the CPU bound every checkpoint carries, and a change invalidates every checkpoint that exists (SHARD-30).
const cpuFeatures = "fpu,vme,de,pse,tsc,msr,pae,mce,cx8,apic,sep,mtrr,pge,mca,cmov,pat,pse36,clflush,mmx,fxsr," +
	"sse,sse2,ht,syscall,nx,rdtscp,lm,pni,pclmulqdq,ssse3,fma,cx16,sse4_1,sse4_2,movbe,popcnt,aes," +
	"xsave,osxsave,avx,f16c,rdrand,lahf_lm,abm,fsgsbase,bmi1,avx2,bmi2,rdseed,adx,xsaveopt,xsavec,xgetbv1,xsaves"

// cpuFeaturesFor names x86 flags only, and runsc on arm64 refuses to create a sandbox whose annotation holds one (SHARD-791).
func cpuFeaturesFor(goarch string) (string, bool) {
	if goarch != "amd64" {
		return "", false
	}

	return cpuFeatures, true
}

// CgroupParent is the one cgroup every sandbox sits under, so nothing of shard's lands at the root.
const CgroupParent = "shard"

// CgroupsPath is where the sandbox's cgroup sits under the host cgroup root.
func CgroupsPath(id string) string {
	return "/" + CgroupParent + "/" + id
}

// defaultCapabilities is the runc default set. It is the ceiling, and a sandbox never gains more.
var defaultCapabilities = []string{
	"CAP_AUDIT_WRITE",
	"CAP_CHOWN",
	"CAP_DAC_OVERRIDE",
	"CAP_FOWNER",
	"CAP_FSETID",
	"CAP_KILL",
	"CAP_MKNOD",
	"CAP_NET_BIND_SERVICE",
	"CAP_NET_RAW",
	"CAP_SETFCAP",
	"CAP_SETGID",
	"CAP_SETPCAP",
	"CAP_SETUID",
	"CAP_SYS_CHROOT",
}

// maskedPaths hide host state that leaks through /proc even inside a sandbox.
var maskedPaths = []string{
	"/proc/acpi",
	"/proc/asound",
	"/proc/kcore",
	"/proc/keys",
	"/proc/latency_stats",
	"/proc/timer_list",
	"/proc/timer_stats",
	"/proc/sched_debug",
	"/proc/scsi",
	"/sys/firmware",
}

var readonlyPaths = []string{
	"/proc/bus",
	"/proc/fs",
	"/proc/irq",
	"/proc/sys",
	"/proc/sysrq-trigger",
}

// A tmpfs page is guest memory the sentry holds, so the host cgroup charges it against the sandbox's
// bound. A mount larger than the bound therefore lets a guest end its own sandbox with dd and no
// privilege at all, so /dev/shm never exceeds the bound and /dev is read-only.
const shmTmpfsMiB = 64

// shmSize caps /dev/shm at the Docker default, which is what a workload that uses shared memory
// expects, and a bound smaller than that wins.
func shmSize(r models.Resources) int64 {
	if r.MemoryMiB <= 0 {
		return shmTmpfsMiB
	}

	return min(shmTmpfsMiB, r.MemoryMiB)
}

func tmpfsSize(mib int64) string {
	return fmt.Sprintf("size=%dm", mib)
}

func mounts(shardDir, logsDir, tmpDir, initPath string, r models.Resources) []specs.Mount {
	return []specs.Mount{
		{Destination: "/proc", Type: "proc", Source: "proc", Options: []string{"nosuid", "noexec", "nodev"}},
		// gVisor mounts its own devtmpfs here and drops our size=, so the only bound left is ro: a
		// writable /dev reports half the host's memory and a guest fills it to kill its own sandbox.
		{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "strictatime", "mode=755", "ro"}},
		{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
		{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777", tmpfsSize(shmSize(r))}},
		{Destination: "/dev/mqueue", Type: "mqueue", Source: "mqueue", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
		// runsc puts an unsized tmpfs on an empty /tmp, and tmpfs is guest memory: 200 MB of dd killed a sandbox.
		{Destination: "/tmp", Type: "bind", Source: tmpDir, Options: []string{"rbind", "rw", "nosuid", "nodev"}},
		// The host side of this one holds the started file shard-init writes.
		{Destination: guestShardDir, Type: "bind", Source: shardDir, Options: []string{"rbind", "rw", "nosuid", "nodev"}},
		// Mounted after its parent, and read-only: the guest may run the supervisor and never replace it.
		{Destination: GuestInitPath, Type: "bind", Source: initPath, Options: []string{"rbind", "ro", "nosuid", "nodev"}},
		// Mounted after its parent too: shard-init writes each process's log here, and the host reads it.
		{Destination: path.Join(guestShardDir, supervisor.ProcessLogs), Type: "bind", Source: logsDir, Options: []string{"rbind", "rw", "nosuid", "nodev"}},
	}
}

// namespaces gives the sandbox its own everything. An empty netns path means one the runtime creates.
func namespaces(network models.NetworkSpec) []specs.LinuxNamespace {
	list := []specs.LinuxNamespace{
		{Type: specs.PIDNamespace},
		{Type: specs.IPCNamespace},
		{Type: specs.UTSNamespace},
		{Type: specs.MountNamespace},
		{Type: specs.NetworkNamespace, Path: network.NetnsPath},
	}

	// Only a substrate that runs the guest in a user namespace of its own gets one: the config of a
	// gVisor sandbox must not change by a byte.
	if network.Userns.Set() {
		list = append(list, specs.LinuxNamespace{Type: specs.UserNamespace, Path: network.Userns.Path})
	}

	return list
}

// idMappings is the guest's view of the user namespace it joins, which the runtime checks against the
// namespace itself. Nil when the guest joins none.
func idMappings(userns models.UserNamespace) []specs.LinuxIDMapping {
	if !userns.Set() {
		return nil
	}

	return []specs.LinuxIDMapping{{ContainerID: 0, HostID: userns.HostID, Size: userns.Size}}
}
