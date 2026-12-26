---
"useshards": patch
"useshards-python": patch
---

`shard serve` accepts sandbox tokens as API keys. A service makes one with `POST /v0/tokens`, limited to the sandboxes, scopes and time it names, and the SDK works with it on those sandboxes. The error code `token_limit` (status 429) says that a token made too many of them.
