from enum import StrEnum


class VPNViewStatus(StrEnum):
    CONNECTED = "connected"
    CONNECTING = "connecting"
    FAILED = "failed"

    def __str__(self) -> str:
        return str(self.value)
