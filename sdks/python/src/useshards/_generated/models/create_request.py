from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, BinaryIO, Generator, TextIO, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.create_request_secret_env import CreateRequestSecretEnv
    from ..models.port_forward import PortForward
    from ..models.resource_request import ResourceRequest
    from ..models.sandbox_secret_spec import SandboxSecretSpec


T = TypeVar("T", bound="CreateRequest")


@_attrs_define
class CreateRequest:
    env: list[str] | Unset = UNSET
    image: str | Unset = UNSET
    name: str | Unset = UNSET
    policy: str | Unset = UNSET
    ports: list[PortForward] | Unset = UNSET
    resources: ResourceRequest | Unset = UNSET
    sandbox_secrets: list[SandboxSecretSpec] | Unset = UNSET
    secret_env: CreateRequestSecretEnv | Unset = UNSET
    secrets: list[str] | Unset = UNSET
    snapshot: str | Unset = UNSET
    ssh_keys: list[str] | Unset = UNSET
    stop_grace_seconds: int | Unset = UNSET
    user: str | Unset = UNSET
    vpns: list[str] | Unset = UNSET
    workdir: str | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        from ..models.create_request_secret_env import (
            CreateRequestSecretEnv,  # noqa: PLC0415
        )
        from ..models.port_forward import PortForward  # noqa: PLC0415
        from ..models.resource_request import ResourceRequest  # noqa: PLC0415
        from ..models.sandbox_secret_spec import SandboxSecretSpec  # noqa: PLC0415

        env: list[str] | Unset = UNSET
        if not isinstance(self.env, Unset):
            env = self.env

        image = self.image

        name = self.name

        policy = self.policy

        ports: list[dict[str, Any]] | Unset = UNSET
        if not isinstance(self.ports, Unset):
            ports = []
            for ports_item_data in self.ports:
                ports_item = ports_item_data.to_dict()
                ports.append(ports_item)

        resources: dict[str, Any] | Unset = UNSET
        if not isinstance(self.resources, Unset):
            resources = self.resources.to_dict()

        sandbox_secrets: list[dict[str, Any]] | Unset = UNSET
        if not isinstance(self.sandbox_secrets, Unset):
            sandbox_secrets = []
            for sandbox_secrets_item_data in self.sandbox_secrets:
                sandbox_secrets_item = sandbox_secrets_item_data.to_dict()
                sandbox_secrets.append(sandbox_secrets_item)

        secret_env: dict[str, Any] | Unset = UNSET
        if not isinstance(self.secret_env, Unset):
            secret_env = self.secret_env.to_dict()

        secrets: list[str] | Unset = UNSET
        if not isinstance(self.secrets, Unset):
            secrets = self.secrets

        snapshot = self.snapshot

        ssh_keys: list[str] | Unset = UNSET
        if not isinstance(self.ssh_keys, Unset):
            ssh_keys = self.ssh_keys

        stop_grace_seconds = self.stop_grace_seconds

        user = self.user

        vpns: list[str] | Unset = UNSET
        if not isinstance(self.vpns, Unset):
            vpns = self.vpns

        workdir = self.workdir

        field_dict: dict[str, Any] = {}

        field_dict.update({})
        if env is not UNSET:
            field_dict["env"] = env
        if image is not UNSET:
            field_dict["image"] = image
        if name is not UNSET:
            field_dict["name"] = name
        if policy is not UNSET:
            field_dict["policy"] = policy
        if ports is not UNSET:
            field_dict["ports"] = ports
        if resources is not UNSET:
            field_dict["resources"] = resources
        if sandbox_secrets is not UNSET:
            field_dict["sandbox_secrets"] = sandbox_secrets
        if secret_env is not UNSET:
            field_dict["secret_env"] = secret_env
        if secrets is not UNSET:
            field_dict["secrets"] = secrets
        if snapshot is not UNSET:
            field_dict["snapshot"] = snapshot
        if ssh_keys is not UNSET:
            field_dict["ssh_keys"] = ssh_keys
        if stop_grace_seconds is not UNSET:
            field_dict["stop_grace_seconds"] = stop_grace_seconds
        if user is not UNSET:
            field_dict["user"] = user
        if vpns is not UNSET:
            field_dict["vpns"] = vpns
        if workdir is not UNSET:
            field_dict["workdir"] = workdir

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.create_request_secret_env import (
            CreateRequestSecretEnv,  # noqa: PLC0415
        )
        from ..models.port_forward import PortForward  # noqa: PLC0415
        from ..models.resource_request import ResourceRequest  # noqa: PLC0415
        from ..models.sandbox_secret_spec import SandboxSecretSpec  # noqa: PLC0415

        d = dict(src_dict)
        env = cast(list[str], d.pop("env", UNSET))

        image = d.pop("image", UNSET)

        name = d.pop("name", UNSET)

        policy = d.pop("policy", UNSET)

        _ports = d.pop("ports", UNSET)
        ports: list[PortForward] | Unset = UNSET
        if _ports is not UNSET:
            ports = []
            for ports_item_data in _ports:
                ports_item = PortForward.from_dict(ports_item_data)

                ports.append(ports_item)

        _resources = d.pop("resources", UNSET)
        resources: ResourceRequest | Unset
        if isinstance(_resources, Unset):
            resources = UNSET
        else:
            resources = ResourceRequest.from_dict(_resources)

        _sandbox_secrets = d.pop("sandbox_secrets", UNSET)
        sandbox_secrets: list[SandboxSecretSpec] | Unset = UNSET
        if _sandbox_secrets is not UNSET:
            sandbox_secrets = []
            for sandbox_secrets_item_data in _sandbox_secrets:
                sandbox_secrets_item = SandboxSecretSpec.from_dict(
                    sandbox_secrets_item_data
                )

                sandbox_secrets.append(sandbox_secrets_item)

        _secret_env = d.pop("secret_env", UNSET)
        secret_env: CreateRequestSecretEnv | Unset
        if isinstance(_secret_env, Unset):
            secret_env = UNSET
        else:
            secret_env = CreateRequestSecretEnv.from_dict(_secret_env)

        secrets = cast(list[str], d.pop("secrets", UNSET))

        snapshot = d.pop("snapshot", UNSET)

        ssh_keys = cast(list[str], d.pop("ssh_keys", UNSET))

        stop_grace_seconds = d.pop("stop_grace_seconds", UNSET)

        user = d.pop("user", UNSET)

        vpns = cast(list[str], d.pop("vpns", UNSET))

        workdir = d.pop("workdir", UNSET)

        create_request = cls(
            env=env,
            image=image,
            name=name,
            policy=policy,
            ports=ports,
            resources=resources,
            sandbox_secrets=sandbox_secrets,
            secret_env=secret_env,
            secrets=secrets,
            snapshot=snapshot,
            ssh_keys=ssh_keys,
            stop_grace_seconds=stop_grace_seconds,
            user=user,
            vpns=vpns,
            workdir=workdir,
        )

        return create_request
