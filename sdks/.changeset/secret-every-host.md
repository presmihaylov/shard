---
"useshards": patch
"useshards-python": patch
---

`secrets.set()` takes `destinations: ["*"]` to send the value to every HTTPS host the sandbox's policy lets it reach. `*` must be the only destination; the daemon refuses it beside another host.
