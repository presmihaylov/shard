from __future__ import annotations

import datetime
from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.ssh_server import SSHServer


T = TypeVar("T", bound="SSHKeyView")


@_attrs_define
class SSHKeyView:
    fingerprint: str
    name: str
    public_key: str
    sandboxes: list[str]
    servers: list[SSHServer]
    updated_at: datetime.datetime

    def to_dict(self) -> dict[str, Any]:
        from ..models.ssh_server import SSHServer  # noqa: PLC0415

        fingerprint = self.fingerprint

        name = self.name

        public_key = self.public_key

        sandboxes = self.sandboxes

        servers = []
        for servers_item_data in self.servers:
            servers_item = servers_item_data.to_dict()
            servers.append(servers_item)

        updated_at = self.updated_at.isoformat()

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "fingerprint": fingerprint,
                "name": name,
                "public_key": public_key,
                "sandboxes": sandboxes,
                "servers": servers,
                "updated_at": updated_at,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.ssh_server import SSHServer  # noqa: PLC0415

        d = dict(src_dict)
        fingerprint = d.pop("fingerprint")

        name = d.pop("name")

        public_key = d.pop("public_key")

        sandboxes = cast(list[str], d.pop("sandboxes"))

        servers = []
        _servers = d.pop("servers")
        for servers_item_data in _servers:
            servers_item = SSHServer.from_dict(servers_item_data)

            servers.append(servers_item)

        updated_at = datetime.datetime.fromisoformat(d.pop("updated_at"))

        ssh_key_view = cls(
            fingerprint=fingerprint,
            name=name,
            public_key=public_key,
            sandboxes=sandboxes,
            servers=servers,
            updated_at=updated_at,
        )

        return ssh_key_view
