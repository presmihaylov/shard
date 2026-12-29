from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="RebuildRequest")


@_attrs_define
class RebuildRequest:
    image: str
    keep: list[str] | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        image = self.image

        keep: list[str] | Unset = UNSET
        if not isinstance(self.keep, Unset):
            keep = self.keep

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "image": image,
            }
        )
        if keep is not UNSET:
            field_dict["keep"] = keep

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        image = d.pop("image")

        keep = cast(list[str], d.pop("keep", UNSET))

        rebuild_request = cls(
            image=image,
            keep=keep,
        )

        return rebuild_request
