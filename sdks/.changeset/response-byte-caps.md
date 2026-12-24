---
"useshards": patch
"useshards-python": patch
---

An answer the SDK reads into memory, such as `files.read` or `files.list`, stops at `maxResponseBytes` (Python `max_response_bytes`), 64 MiB by default, and raises `ResponseTooLargeError`. Downloads still stream at any size. Command output capture, WebSocket messages in many fragments, and tar extended headers are bounded too, so a hostile sandbox cannot exhaust the SDK's memory.
