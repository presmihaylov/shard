---
"useshards": patch
"useshards-python": patch
---

`sandboxSecrets` (`sandbox_secrets` in Python) sets, lists and removes secrets one sandbox owns: another sandbox may use the same name and placeholder, a new value or destinations take effect at once in any state, and each goes with its sandbox. `create()` takes `sandboxSecrets` (`sandbox_secrets`, a list of `SandboxSecret`), and a `SandboxInfo` gains `sandboxSecrets` (`sandbox_secrets`).
