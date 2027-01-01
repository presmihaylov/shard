from enum import StrEnum


class VPNViewType(StrEnum):
    TAILSCALE = "tailscale"
    WIREGUARD = "wireguard"

    def __str__(self) -> str:
        return str(self.value)
