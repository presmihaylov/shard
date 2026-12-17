---
"useshards": patch
"useshards-python": patch
---

`secrets.grant()` takes `env` to put the placeholder in another variable, and `noEnv` (`no_env` in Python) to set no variable, which also reaches a running or paused sandbox already behind the proxy. `create()` takes `secretEnv` (`secret_env`), and a `SandboxInfo` gains `secretEnv` (`secret_env`).
