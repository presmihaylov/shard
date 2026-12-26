from __future__ import annotations

import datetime
from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="CreatedToken")


@_attrs_define
class CreatedToken:
    connect_before: datetime.datetime | None
    expires_at: datetime.datetime
    id: str
    sandboxes: list[str]
    scopes: list[str]
    single_use: bool
    token: str

    def to_dict(self) -> dict[str, Any]:
        connect_before: None | str
        if isinstance(self.connect_before, datetime.datetime):
            connect_before = self.connect_before.isoformat()
        else:
            connect_before = self.connect_before

        expires_at = self.expires_at.isoformat()

        id = self.id

        sandboxes = self.sandboxes

        scopes = self.scopes

        single_use = self.single_use

        token = self.token

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "connect_before": connect_before,
                "expires_at": expires_at,
                "id": id,
                "sandboxes": sandboxes,
                "scopes": scopes,
                "single_use": single_use,
                "token": token,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)

        def _parse_connect_before(data: object) -> datetime.datetime | None:
            if data is None:
                return data
            try:
                if not isinstance(data, str):
                    raise TypeError()
                connect_before_type_0 = datetime.datetime.fromisoformat(data)

                return connect_before_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(datetime.datetime | None, data)

        connect_before = _parse_connect_before(d.pop("connect_before"))

        expires_at = datetime.datetime.fromisoformat(d.pop("expires_at"))

        id = d.pop("id")

        sandboxes = cast(list[str], d.pop("sandboxes"))

        scopes = cast(list[str], d.pop("scopes"))

        single_use = d.pop("single_use")

        token = d.pop("token")

        created_token = cls(
            connect_before=connect_before,
            expires_at=expires_at,
            id=id,
            sandboxes=sandboxes,
            scopes=scopes,
            single_use=single_use,
            token=token,
        )

        return created_token
