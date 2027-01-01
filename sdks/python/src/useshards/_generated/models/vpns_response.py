from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.vpn_view import VPNView


T = TypeVar("T", bound="VpnsResponse")


@_attrs_define
class VpnsResponse:
    next_: None | str
    vpns: list[VPNView]
    warnings: list[str] | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        from ..models.vpn_view import VPNView  # noqa: PLC0415

        next_: None | str
        next_ = self.next_

        vpns = []
        for vpns_item_data in self.vpns:
            vpns_item = vpns_item_data.to_dict()
            vpns.append(vpns_item)

        warnings: list[str] | Unset = UNSET
        if not isinstance(self.warnings, Unset):
            warnings = self.warnings

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "next": next_,
                "vpns": vpns,
            }
        )
        if warnings is not UNSET:
            field_dict["warnings"] = warnings

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.vpn_view import VPNView  # noqa: PLC0415

        d = dict(src_dict)

        def _parse_next_(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        next_ = _parse_next_(d.pop("next"))

        vpns = []
        _vpns = d.pop("vpns")
        for vpns_item_data in _vpns:
            vpns_item = VPNView.from_dict(vpns_item_data)

            vpns.append(vpns_item)

        warnings = cast(list[str], d.pop("warnings", UNSET))

        vpns_response = cls(
            next_=next_,
            vpns=vpns,
            warnings=warnings,
        )

        return vpns_response
