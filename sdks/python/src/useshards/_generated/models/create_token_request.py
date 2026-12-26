from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="CreateTokenRequest")


@_attrs_define
class CreateTokenRequest:
    expires_in_seconds: int
    sandboxes: list[str]
    scopes: list[str]
    connect_within_seconds: int | Unset = UNSET
    single_use: bool | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        expires_in_seconds = self.expires_in_seconds

        sandboxes = self.sandboxes

        scopes = self.scopes

        connect_within_seconds = self.connect_within_seconds

        single_use = self.single_use

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "expires_in_seconds": expires_in_seconds,
                "sandboxes": sandboxes,
                "scopes": scopes,
            }
        )
        if connect_within_seconds is not UNSET:
            field_dict["connect_within_seconds"] = connect_within_seconds
        if single_use is not UNSET:
            field_dict["single_use"] = single_use

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        expires_in_seconds = d.pop("expires_in_seconds")

        sandboxes = cast(list[str], d.pop("sandboxes"))

        scopes = cast(list[str], d.pop("scopes"))

        connect_within_seconds = d.pop("connect_within_seconds", UNSET)

        single_use = d.pop("single_use", UNSET)

        create_token_request = cls(
            expires_in_seconds=expires_in_seconds,
            sandboxes=sandboxes,
            scopes=scopes,
            connect_within_seconds=connect_within_seconds,
            single_use=single_use,
        )

        return create_token_request
