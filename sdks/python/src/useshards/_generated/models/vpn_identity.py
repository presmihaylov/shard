from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="VPNIdentity")


@_attrs_define
class VPNIdentity:
    addresses: list[str]
    device_name: str | Unset = UNSET
    tags: list[str] | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        addresses = self.addresses

        device_name = self.device_name

        tags: list[str] | Unset = UNSET
        if not isinstance(self.tags, Unset):
            tags = self.tags

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "addresses": addresses,
            }
        )
        if device_name is not UNSET:
            field_dict["device_name"] = device_name
        if tags is not UNSET:
            field_dict["tags"] = tags

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        addresses = cast(list[str], d.pop("addresses"))

        device_name = d.pop("device_name", UNSET)

        tags = cast(list[str], d.pop("tags", UNSET))

        vpn_identity = cls(
            addresses=addresses,
            device_name=device_name,
            tags=tags,
        )

        return vpn_identity
