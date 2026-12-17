---
"useshards": patch
"useshards-python": patch
---

A sandbox's stop takes the grace each process gets after SIGTERM before the kill, from 0 to 900 seconds, as `stop({ graceSeconds })` in TypeScript and `stop(grace_seconds=...)` in Python; left out, the sandbox's own grace applies. A create sets that grace for every stop, forced remove and kill of the sandbox, as `stopGraceSeconds` in TypeScript and `stop_grace_seconds` in Python; left out, 30 seconds. The sandbox info gains `stopGraceSeconds` (`stop_grace_seconds` in Python).
