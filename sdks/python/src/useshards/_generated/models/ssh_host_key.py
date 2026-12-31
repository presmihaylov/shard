from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="SSHHostKey")


@_attrs_define
class SSHHostKey:
    fingerprint: str
    host_key: str

    def to_dict(self) -> dict[str, Any]:
        fingerprint = self.fingerprint

        host_key = self.host_key

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "fingerprint": fingerprint,
                "host_key": host_key,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        fingerprint = d.pop("fingerprint")

        host_key = d.pop("host_key")

        ssh_host_key = cls(
            fingerprint=fingerprint,
            host_key=host_key,
        )

        return ssh_host_key
