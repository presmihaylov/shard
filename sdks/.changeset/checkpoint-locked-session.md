---
"useshards": patch
"useshards-python": patch
---

`resume()` raises `CheckpointLockedSessionError`, a subclass of `ConflictError`, when the daemon refuses with `checkpoint_locked_session`: on `vz`, macOS will not restore the saved memory while the Mac's login session is locked. Unlock the Mac and resume again, or stop the sandbox and start it to boot it from its disk.
