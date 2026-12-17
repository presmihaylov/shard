from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="GrantRequest")


@_attrs_define
class GrantRequest:
    env: str | Unset = UNSET
    no_env: bool | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        env = self.env

        no_env = self.no_env

        field_dict: dict[str, Any] = {}

        field_dict.update({})
        if env is not UNSET:
            field_dict["env"] = env
        if no_env is not UNSET:
            field_dict["no_env"] = no_env

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        env = d.pop("env", UNSET)

        no_env = d.pop("no_env", UNSET)

        grant_request = cls(
            env=env,
            no_env=no_env,
        )

        return grant_request
