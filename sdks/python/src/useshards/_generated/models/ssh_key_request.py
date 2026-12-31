from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="SSHKeyRequest")


@_attrs_define
class SSHKeyRequest:
    private_key: str
    force: bool | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        private_key = self.private_key

        force = self.force

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "private_key": private_key,
            }
        )
        if force is not UNSET:
            field_dict["force"] = force

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        private_key = d.pop("private_key")

        force = d.pop("force", UNSET)

        ssh_key_request = cls(
            private_key=private_key,
            force=force,
        )

        return ssh_key_request
