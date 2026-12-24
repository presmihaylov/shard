---
"useshards": patch
"useshards-python": patch
---

`shard serve` caps the connections one API key holds open at once, 1024 by default, and all keys together, 4096 by default. A request past either cap raises an `APIError` with status 429 and code `connection_limit`. Close a stream you no longer need, such as a finished log follow, and try again.
