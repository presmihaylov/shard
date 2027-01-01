from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..models.vpn_request_type import VPNRequestType
from ..types import UNSET, Unset

T = TypeVar("T", bound="VPNRequest")


@_attrs_define
class VPNRequest:
    type_: VPNRequestType
    auth_key: str | Unset = UNSET
    config: str | Unset = UNSET
    hostname: str | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        type_ = self.type_.value

        auth_key = self.auth_key

        config = self.config

        hostname = self.hostname

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "type": type_,
            }
        )
        if auth_key is not UNSET:
            field_dict["auth_key"] = auth_key
        if config is not UNSET:
            field_dict["config"] = config
        if hostname is not UNSET:
            field_dict["hostname"] = hostname

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        type_ = VPNRequestType(d.pop("type"))

        auth_key = d.pop("auth_key", UNSET)

        config = d.pop("config", UNSET)

        hostname = d.pop("hostname", UNSET)

        vpn_request = cls(
            type_=type_,
            auth_key=auth_key,
            config=config,
            hostname=hostname,
        )

        return vpn_request
