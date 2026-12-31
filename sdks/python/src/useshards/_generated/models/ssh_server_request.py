from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="SSHServerRequest")


@_attrs_define
class SSHServerRequest:
    host: str
    host_key: str
    user: str
    port: int | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        host = self.host

        host_key = self.host_key

        user = self.user

        port = self.port

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "host": host,
                "host_key": host_key,
                "user": user,
            }
        )
        if port is not UNSET:
            field_dict["port"] = port

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        host = d.pop("host")

        host_key = d.pop("host_key")

        user = d.pop("user")

        port = d.pop("port", UNSET)

        ssh_server_request = cls(
            host=host,
            host_key=host_key,
            user=user,
            port=port,
        )

        return ssh_server_request
