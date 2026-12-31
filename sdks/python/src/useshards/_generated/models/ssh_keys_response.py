from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.ssh_key_view import SSHKeyView


T = TypeVar("T", bound="SshKeysResponse")


@_attrs_define
class SshKeysResponse:
    next_: None | str
    ssh_keys: list[SSHKeyView]
    warnings: list[str] | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        from ..models.ssh_key_view import SSHKeyView  # noqa: PLC0415

        next_: None | str
        next_ = self.next_

        ssh_keys = []
        for ssh_keys_item_data in self.ssh_keys:
            ssh_keys_item = ssh_keys_item_data.to_dict()
            ssh_keys.append(ssh_keys_item)

        warnings: list[str] | Unset = UNSET
        if not isinstance(self.warnings, Unset):
            warnings = self.warnings

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "next": next_,
                "ssh_keys": ssh_keys,
            }
        )
        if warnings is not UNSET:
            field_dict["warnings"] = warnings

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.ssh_key_view import SSHKeyView  # noqa: PLC0415

        d = dict(src_dict)

        def _parse_next_(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        next_ = _parse_next_(d.pop("next"))

        ssh_keys = []
        _ssh_keys = d.pop("ssh_keys")
        for ssh_keys_item_data in _ssh_keys:
            ssh_keys_item = SSHKeyView.from_dict(ssh_keys_item_data)

            ssh_keys.append(ssh_keys_item)

        warnings = cast(list[str], d.pop("warnings", UNSET))

        ssh_keys_response = cls(
            next_=next_,
            ssh_keys=ssh_keys,
            warnings=warnings,
        )

        return ssh_keys_response
