---
"useshards": patch
"useshards-python": patch
---

`downloadDir` (`download_dir` in Python) refuses an entry name or symlink target that a Windows host would read as path syntax: a `..` behind a backslash, a drive letter, a UNC or backslash root, and on Windows any backslash or colon. It checks that each path stays under the target before it makes any directory, so a malicious sandbox can no longer write outside the target on Windows.
