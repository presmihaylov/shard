# useshards-python

## 0.1.11

### Patch Changes

- f1b3e72: The comments say that a sandbox or snapshot is found by its id or name. The daemon has never matched an id prefix. More API types carry a description.
- db176ff: `rebuild` moves a sandbox to another image and keeps the changes under the paths you name. `capabilities()` gains `rebuild`, which says whether the server's provider supports it.
- c7b8606: `shard serve` accepts sandbox tokens as API keys. A service makes one with `POST /v0/tokens`, limited to the sandboxes, scopes and time it names, and the SDK works with it on those sandboxes. The error code `token_limit` (status 429) says that a token made too many of them.
- 5324686: `sshKeys` (`ssh_keys` in Python) stores ssh keys a sandbox logs in to servers with and can never read: `create` or `set` a key, `scan` and `allow` a server, and `grant` it to a sandbox, running or not. `create()` takes `sshKeys` (`ssh_keys`), and a `SandboxInfo` gains `sshKeys` (`ssh_keys`).

## 0.1.10

### Patch Changes

- c6fb27f: `shard serve` caps the connections one API key holds open at once, 1024 by default, and all keys together, 4096 by default. A request past either cap raises an `APIError` with status 429 and code `connection_limit`. Close a stream you no longer need, such as a finished log follow, and try again.

## 0.1.9

### Patch Changes

- c96da9e: An answer the SDK reads into memory, such as `files.read` or `files.list`, stops at `maxResponseBytes` (Python `max_response_bytes`), 64 MiB by default, and raises `ResponseTooLargeError`. Downloads still stream at any size. Command output capture, WebSocket messages in many fragments, and tar extended headers are bounded too, so a hostile sandbox cannot exhaust the SDK's memory.
- ffd293c: `downloadDir` (`download_dir` in Python) refuses an entry name or symlink target that a Windows host would read as path syntax: a `..` behind a backslash, a drive letter, a UNC or backslash root, and on Windows any backslash or colon. It checks that each path stays under the target before it makes any directory, so a malicious sandbox can no longer write outside the target on Windows.

## 0.1.8

### Patch Changes

- b39bac4: `sandboxSecrets` (`sandbox_secrets` in Python) sets, lists and removes secrets one sandbox owns: another sandbox may use the same name and placeholder, a new value or destinations take effect at once in any state, and each goes with its sandbox. `create()` takes `sandboxSecrets` (`sandbox_secrets`, a list of `SandboxSecret`), and a `SandboxInfo` gains `sandboxSecrets` (`sandbox_secrets`).

## 0.1.7

### Patch Changes

- af999bd: `resume()` raises `CheckpointIncompatibleError`, a subclass of `ConflictError`, when the daemon refuses with `checkpoint_incompatible`: the runtime or the host changed since the pause, so the saved memory cannot be loaded. Stop the sandbox and start it again to boot it from its disk.
- 18d1259: `fork()` on `vz` raises `CheckpointLockedSessionError` when the Mac's login session is locked, as `resume()` does, instead of a `ServerError`. The source runs on untouched and no fork is made. Unlock the Mac and fork again.
- f647bf4: `resume()` raises `CheckpointLockedSessionError`, a subclass of `ConflictError`, when the daemon refuses with `checkpoint_locked_session`: on `vz`, macOS will not restore the saved memory while the Mac's login session is locked. Unlock the Mac and resume again, or stop the sandbox and start it to boot it from its disk.
- a69a659: A sandbox gains `resize()`, which changes the memory, vCPU, disk or swap bounds of a stopped sandbox, as memoryMiB, vcpus, diskMiB and swapMiB in TypeScript and memory_mib, vcpus, disk_mib and swap_mib in Python. A bound left out keeps the sandbox's own. The disk only grows. `capabilities()` gains `resize`, true on every provider, and `diskGrow` (`disk_grow` in Python), true where a resize can grow the disk.
- ca0a033: `secrets.set()` takes `destinations: ["*"]` to send the value to every HTTPS host the sandbox's policy lets it reach. `*` must be the only destination; the daemon refuses it beside another host.
- 819447d: `secrets.grant()` takes `env` to put the placeholder in another variable, and `noEnv` (`no_env` in Python) to set no variable, which also reaches a running or paused sandbox already behind the proxy. `create()` takes `secretEnv` (`secret_env`), and a `SandboxInfo` gains `secretEnv` (`secret_env`).
- ba7eff4: A sandbox's stop takes the grace each process gets after SIGTERM before the kill, from 0 to 900 seconds, as `stop({ graceSeconds })` in TypeScript and `stop(grace_seconds=...)` in Python; left out, the sandbox's own grace applies. A create sets that grace for every stop, forced remove and kill of the sandbox, as `stopGraceSeconds` in TypeScript and `stop_grace_seconds` in Python; left out, 30 seconds. The sandbox info gains `stopGraceSeconds` (`stop_grace_seconds` in Python).

## 0.1.6

### Patch Changes

- bfd146d: The README covers install, connecting to a server, a quickstart and a link to the docs, which are the reference for every verb.

## 0.1.5

### Patch Changes

- d890cf3: Breaking: a sandbox runs named processes in place of one app. `sandbox.run(command, { name, restart })` starts a process that shard-init supervises and returns a `Process` with `wait()`, `logs()`, `followLogs()` (`follow_logs()` in Python) and `kill()`; `sandbox.processes.list()` and `get(name)` find them again, and the restart policy defaults to `unless-stopped`. `shard.run(image, command)`, `App`, and the sandbox's own `logs()` and `followLogs()` are gone, `create()` takes no command or restart, a sandbox record lists `processes` in place of `app`, and the error codes `no_app` and `app_ended` give way to `no_process` and `process_limit`. A run of a name that still runs answers `name_taken`.

## 0.1.4

### Patch Changes

- 35f836d: A sandbox record says what the host's memory kills did to it, and when the daemon starts it again, as oom in both SDKs.
- 049e976: A create or run takes a swap file size, as swapMiB in TypeScript and swap_mib in Python, and a sandbox record's resources name it. Left out, the daemon picks 2048 MiB on firecracker and vz and none on gvisor, runc and sysbox. `capabilities()` gains `swap`, true where a swap above 0 is allowed.

## 0.1.3

### Patch Changes

- d32ac0f: Forward a host port into a sandbox with `sandbox.ports.add`, `list` and `remove`, list every forward with `shard.ports()`, and forward ports from the first start with the create option `ports`. A sandbox record names its forwards, and capabilities say whether the provider forwards ports.

## 0.1.2

### Patch Changes

- 03bcd2b: A sandbox record names the sandbox it was forked from, as forkedFrom in TypeScript and forked_from in Python.

## 0.1.1

### Patch Changes

- 2939f8d: Clearer wording in the README, the docstrings and the error messages.

## 0.1.0

### Patch Changes

- 52385e8: First stable release.
