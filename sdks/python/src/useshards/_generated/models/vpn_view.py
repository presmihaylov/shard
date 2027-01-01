from __future__ import annotations

import datetime
from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..models.vpn_view_status import VPNViewStatus
from ..models.vpn_view_type import VPNViewType
from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.vpn_identity import VPNIdentity


T = TypeVar("T", bound="VPNView")


@_attrs_define
class VPNView:
    domains: list[str]
    identity: VPNIdentity
    name: str
    routes: list[str]
    sandboxes: list[str]
    status: VPNViewStatus
    type_: VPNViewType
    updated_at: datetime.datetime
    owner: str | Unset = UNSET
    reason: str | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        from ..models.vpn_identity import VPNIdentity  # noqa: PLC0415

        domains = self.domains

        identity = self.identity.to_dict()

        name = self.name

        routes = self.routes

        sandboxes = self.sandboxes

        status = self.status.value

        type_ = self.type_.value

        updated_at = self.updated_at.isoformat()

        owner = self.owner

        reason = self.reason

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "domains": domains,
                "identity": identity,
                "name": name,
                "routes": routes,
                "sandboxes": sandboxes,
                "status": status,
                "type": type_,
                "updated_at": updated_at,
            }
        )
        if owner is not UNSET:
            field_dict["owner"] = owner
        if reason is not UNSET:
            field_dict["reason"] = reason

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.vpn_identity import VPNIdentity  # noqa: PLC0415

        d = dict(src_dict)
        domains = cast(list[str], d.pop("domains"))

        identity = VPNIdentity.from_dict(d.pop("identity"))

        name = d.pop("name")

        routes = cast(list[str], d.pop("routes"))

        sandboxes = cast(list[str], d.pop("sandboxes"))

        status = VPNViewStatus(d.pop("status"))

        type_ = VPNViewType(d.pop("type"))

        updated_at = datetime.datetime.fromisoformat(d.pop("updated_at"))

        owner = d.pop("owner", UNSET)

        reason = d.pop("reason", UNSET)

        vpn_view = cls(
            domains=domains,
            identity=identity,
            name=name,
            routes=routes,
            sandboxes=sandboxes,
            status=status,
            type_=type_,
            updated_at=updated_at,
            owner=owner,
            reason=reason,
        )

        return vpn_view
