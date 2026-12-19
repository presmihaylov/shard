from __future__ import annotations

import datetime
from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..models.secret_info_owner import SecretInfoOwner
from ..types import UNSET, Unset

T = TypeVar("T", bound="SecretInfo")


@_attrs_define
class SecretInfo:
    destinations: list[str]
    name: str
    owner: SecretInfoOwner
    placeholder: str
    updated_at: datetime.datetime
    env: str | Unset = UNSET
    no_env: bool | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        destinations = self.destinations

        name = self.name

        owner = self.owner.value

        placeholder = self.placeholder

        updated_at = self.updated_at.isoformat()

        env = self.env

        no_env = self.no_env

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "destinations": destinations,
                "name": name,
                "owner": owner,
                "placeholder": placeholder,
                "updated_at": updated_at,
            }
        )
        if env is not UNSET:
            field_dict["env"] = env
        if no_env is not UNSET:
            field_dict["no_env"] = no_env

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        destinations = cast(list[str], d.pop("destinations"))

        name = d.pop("name")

        owner = SecretInfoOwner(d.pop("owner"))

        placeholder = d.pop("placeholder")

        updated_at = datetime.datetime.fromisoformat(d.pop("updated_at"))

        env = d.pop("env", UNSET)

        no_env = d.pop("no_env", UNSET)

        secret_info = cls(
            destinations=destinations,
            name=name,
            owner=owner,
            placeholder=placeholder,
            updated_at=updated_at,
            env=env,
            no_env=no_env,
        )

        return secret_info
