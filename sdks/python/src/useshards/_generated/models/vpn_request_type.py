from enum import StrEnum


class VPNRequestType(StrEnum):
    TAILSCALE = "tailscale"
    WIREGUARD = "wireguard"

    def __str__(self) -> str:
        return str(self.value)
