---
"useshards": patch
"useshards-python": patch
---

`sshKeys` (`ssh_keys` in Python) stores ssh keys a sandbox logs in to servers with and can never read: `create` or `set` a key, `scan` and `allow` a server, and `grant` it to a sandbox, running or not. `create()` takes `sshKeys` (`ssh_keys`), and a `SandboxInfo` gains `sshKeys` (`ssh_keys`).
