---
"useshards": patch
"useshards-python": patch
---

`secrets.set()` takes `anyDestination` (`any_destination` in Python), which sends the value to every HTTPS host the sandbox's policy lets it reach. A bare `"*"` destination is still refused, and the option never goes with `destinations`. A `SecretInfo` gains `anyDestination` (`any_destination`).
