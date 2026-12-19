from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="SandboxSecretSpec")


@_attrs_define
class SandboxSecretSpec:
    name: str
    value: str
    destinations: list[str] | Unset = UNSET
    env: str | Unset = UNSET
    no_env: bool | Unset = UNSET
    placeholder: str | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        name = self.name

        value = self.value

        destinations: list[str] | Unset = UNSET
        if not isinstance(self.destinations, Unset):
            destinations = self.destinations

        env = self.env

        no_env = self.no_env

        placeholder = self.placeholder

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "name": name,
                "value": value,
            }
        )
        if destinations is not UNSET:
            field_dict["destinations"] = destinations
        if env is not UNSET:
            field_dict["env"] = env
        if no_env is not UNSET:
            field_dict["no_env"] = no_env
        if placeholder is not UNSET:
            field_dict["placeholder"] = placeholder

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        name = d.pop("name")

        value = d.pop("value")

        destinations = cast(list[str], d.pop("destinations", UNSET))

        env = d.pop("env", UNSET)

        no_env = d.pop("no_env", UNSET)

        placeholder = d.pop("placeholder", UNSET)

        sandbox_secret_spec = cls(
            name=name,
            value=value,
            destinations=destinations,
            env=env,
            no_env=no_env,
            placeholder=placeholder,
        )

        return sandbox_secret_spec
