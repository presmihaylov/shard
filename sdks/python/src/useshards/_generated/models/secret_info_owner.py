from enum import StrEnum


class SecretInfoOwner(StrEnum):
    HOST = "host"
    SANDBOX = "sandbox"

    def __str__(self) -> str:
        return str(self.value)
