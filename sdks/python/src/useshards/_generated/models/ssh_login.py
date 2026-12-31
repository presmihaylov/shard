from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="SSHLogin")


@_attrs_define
class SSHLogin:
    host: str
    user: str
    port: int | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        host = self.host

        user = self.user

        port = self.port

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "host": host,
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

        user = d.pop("user")

        port = d.pop("port", UNSET)

        ssh_login = cls(
            host=host,
            user=user,
            port=port,
        )

        return ssh_login
