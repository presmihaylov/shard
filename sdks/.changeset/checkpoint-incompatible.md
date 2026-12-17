---
"useshards": patch
"useshards-python": patch
---

`resume()` raises `CheckpointIncompatibleError`, a subclass of `ConflictError`, when the daemon refuses with `checkpoint_incompatible`: the runtime or the host changed since the pause, so the saved memory cannot be loaded. Stop the sandbox and start it again to boot it from its disk.
