---
"useshards": patch
"useshards-python": patch
---

`fork()` on `vz` raises `CheckpointLockedSessionError` when the Mac's login session is locked, as `resume()` does, instead of a `ServerError`. The source runs on untouched and no fork is made. Unlock the Mac and fork again.
