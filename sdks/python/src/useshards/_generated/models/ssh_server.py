from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="SSHServer")


@_attrs_define
class SSHServer:
    host: str
    host_key: str
    port: int
    user: str

    def to_dict(self) -> dict[str, Any]:
        host = self.host

        host_key = self.host_key

        port = self.port

        user = self.user

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "host": host,
                "host_key": host_key,
                "port": port,
                "user": user,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        host = d.pop("host")

        host_key = d.pop("host_key")

        port = d.pop("port")

        user = d.pop("user")

        ssh_server = cls(
            host=host,
            host_key=host_key,
            port=port,
            user=user,
        )

        return ssh_server
