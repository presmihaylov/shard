from enum import StrEnum


class DestinationKind(StrEnum):
    CIDR = "cidr"
    DOMAIN = "domain"
    DOMAIN_SUFFIX = "domain-suffix"
    GROUP = "group"
    VPN = "vpn"

    def __str__(self) -> str:
        return str(self.value)
