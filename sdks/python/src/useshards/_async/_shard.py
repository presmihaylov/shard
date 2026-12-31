"""The client: sandboxes made and found, their forwards, and the policies, secrets and snapshots they draw on."""

from __future__ import annotations

import builtins
import warnings
from collections.abc import Mapping, Sequence
from types import TracebackType
from typing import Self

from .. import _types
from .._config import DEFAULT_MAX_RESPONSE_BYTES, PLAIN_WARNING, StrPath, resolve
from .._generated import models
from .._generated.api.meta import get_capabilities, get_version
from .._generated.api.policies import get_policy, list_policies, put_policy, remove_policy
from .._generated.api.ports import list_ports
from .._generated.api.sandboxes import (
    attach_policy,
    create_sandbox,
    detach_policy,
    get_sandbox,
    grant_secret,
    grant_ssh_key,
    list_sandbox_secrets,
    list_sandboxes,
    set_sandbox_secret,
    ungrant_secret,
    ungrant_ssh_key,
)
from .._generated.api.secrets import list_secrets, put_secret, remove_secret
from .._generated.api.snapshots import create_snapshot, get_snapshot, list_snapshots, remove_snapshot
from .._generated.api.ssh_keys import (
    allow_ssh_server,
    create_ssh_key,
    disallow_ssh_server,
    get_ssh_key,
    list_ssh_keys,
    put_ssh_key,
    remove_ssh_key,
    scan_ssh_host_key,
)
from .._generated.types import UNSET
from .._types import (
    Capabilities,
    Policy,
    PolicyRule,
    Port,
    PortForward,
    SandboxInfo,
    SandboxList,
    SandboxSecret,
    SandboxSecretInfo,
    SecretInfo,
    SecretList,
    Snapshot,
    SSHHostKey,
    SSHKeyInfo,
    SSHKeyList,
    Version,
)
from .._wire import AsyncCall, create_body, sandbox_secret_body
from ._sandbox import AsyncSandbox
from ._transport import DEFAULT_TIMEOUT, AsyncTransport

SandboxRef = AsyncSandbox | str


class AsyncShard:
    """A client of one shard daemon. remote and api_key default to SHARD_REMOTE and SHARD_API_KEY. max_response_bytes
    bounds an answer read whole into memory, as files.read, and past it a call raises ResponseTooLargeError."""

    def __init__(
        self,
        remote: str | None = None,
        api_key: str | None = None,
        *,
        ca_file: StrPath | None = None,
        timeout: float | None = DEFAULT_TIMEOUT,
        max_response_bytes: int = DEFAULT_MAX_RESPONSE_BYTES,
    ) -> None:
        settings = resolve(remote, api_key, ca_file, max_response_bytes=max_response_bytes)
        if settings.plain:
            warnings.warn(PLAIN_WARNING, stacklevel=2)
        self._transport = AsyncTransport(settings, timeout)
        self.policies = AsyncPolicies(self._transport)
        self.secrets = AsyncSecrets(self._transport)
        self.sandbox_secrets = AsyncSandboxSecrets(self._transport)
        self.ssh_keys = AsyncSSHKeys(self._transport)
        self.snapshots = AsyncSnapshots(self._transport)

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(
        self, kind: type[BaseException] | None, error: BaseException | None, trace: TracebackType | None
    ) -> None:
        await self.aclose()

    async def aclose(self) -> None:
        await self._transport.aclose()

    async def create(
        self,
        image: str | None = None,
        *,
        snapshot: str | None = None,
        name: str | None = None,
        env: Mapping[str, str] | None = None,
        workdir: str | None = None,
        user: str | None = None,
        secrets: Sequence[str] | None = None,
        secret_env: Mapping[str, str] | None = None,
        sandbox_secrets: Sequence[SandboxSecret] | None = None,
        ssh_keys: Sequence[str] | None = None,
        policy: str | None = None,
        memory_mib: int | None = None,
        vcpus: int | None = None,
        disk_mib: int | None = None,
        ports: Sequence[PortForward] | None = None,
        swap_mib: int | None = None,
        stop_grace_seconds: int | None = None,
    ) -> AsyncSandbox:
        """create a sandbox; stop_grace_seconds, 0 to 900, is how long every stop gives a process to exit, None 30;
        secret_env puts a secret's placeholder in another variable, by secret name;
        sandbox_secrets are the sandbox's own, and go with it;
        ssh_keys are the stored ssh keys it logs in to servers with, and it never gets a private key"""
        body = create_body(
            image,
            snapshot=snapshot,
            name=name,
            env=env,
            workdir=workdir,
            user=user,
            secrets=secrets,
            secret_env=secret_env,
            sandbox_secrets=sandbox_secrets,
            ssh_keys=ssh_keys,
            policy=policy,
            memory_mib=memory_mib,
            vcpus=vcpus,
            disk_mib=disk_mib,
            ports=ports,
            swap_mib=swap_mib,
            stop_grace_seconds=stop_grace_seconds,
        )
        return AsyncSandbox(self._transport, await self._create(body))

    async def get(self, ref: str) -> AsyncSandbox:
        """Return a sandbox by id or name."""
        record = await self._transport.answer(
            models.Inspection, lambda: get_sandbox.asyncio_detailed(ref, client=self._transport.api)
        )
        return AsyncSandbox(self._transport, _types.sandbox_info(record))

    async def list(self, *, all: bool = False) -> SandboxList[AsyncSandbox]:
        """list active sandboxes"""
        sandboxes: builtins.list[AsyncSandbox] = []
        warnings: dict[str, None] = {}
        async for page in self._transport.pages(
            models.SandboxesResponse,
            lambda cursor: list_sandboxes.asyncio_detailed(
                client=self._transport.api, all_=all or UNSET, cursor=cursor
            ),
        ):
            sandboxes.extend(AsyncSandbox(self._transport, _types.sandbox_info(record)) for record in page.sandboxes)
            warnings.update(dict.fromkeys(_types.warning_lines(page.warnings)))
        return SandboxList(sandboxes, builtins.list(warnings))

    async def version(self) -> Version:
        return _types.version(
            await self._transport.answer(
                models.VersionResponse, lambda: get_version.asyncio_detailed(client=self._transport.api)
            )
        )

    async def ports(self) -> builtins.list[Port]:
        """Return the forwards of every sandbox, in host port order."""
        records = await self._transport.listed(
            models.PortsResponse,
            lambda cursor: list_ports.asyncio_detailed(client=self._transport.api, cursor=cursor),
            lambda page: page.ports,
        )
        return [_types.port(record) for record in records]

    async def capabilities(self) -> Capabilities:
        """Return which of the ten lifecycle verbs the provider supports, and whether it gives swap and disk grow."""
        return _types.capabilities(
            await self._transport.answer(
                models.Capabilities, lambda: get_capabilities.asyncio_detailed(client=self._transport.api)
            )
        )

    async def _create(self, body: models.CreateRequest) -> SandboxInfo:
        record = await self._transport.answer(
            models.Sandbox,
            lambda: create_sandbox.asyncio_detailed(client=self._transport.api, body=body, wait=True),
            self._transport.read_bound(None),
        )
        return _types.sandbox_info(record)


class AsyncPolicies:
    """Named egress policies, and which sandbox enforces which."""

    def __init__(self, transport: AsyncTransport) -> None:
        self._transport = transport

    async def set(self, name: str, rules: Sequence[PolicyRule]) -> Policy:
        """Make the policy, or replace every rule of it; a sandbox it is attached to enforces the new rules."""
        body = models.PolicyRequest(
            rules=[models.RuleText(action=models.RuleTextAction(rule.action), rule=rule.rule) for rule in rules]
        )
        record = await self._transport.answer(
            models.PolicyView, lambda: put_policy.asyncio_detailed(name, client=self._transport.api, body=body)
        )
        return _types.policy(record)

    async def get(self, name: str) -> Policy:
        record = await self._transport.answer(
            models.PolicyView, lambda: get_policy.asyncio_detailed(name, client=self._transport.api)
        )
        return _types.policy(record)

    async def list(self) -> builtins.list[Policy]:
        """Every policy with its rules; holders and dns come only from get()."""
        records = await self._transport.listed(
            models.PoliciesResponse,
            lambda cursor: list_policies.asyncio_detailed(client=self._transport.api, cursor=cursor),
            lambda page: page.policies,
        )
        return [_types.policy(record) for record in records]

    async def remove(self, name: str) -> None:
        await self._transport.send(lambda: remove_policy.asyncio_detailed(name, client=self._transport.api))

    async def attach(self, sandbox: SandboxRef, name: str) -> SandboxInfo:
        """Make the sandbox enforce the policy from its next request on; the sandbox must not be running."""
        body = models.PolicyAttachRequest(policy=name)
        return await _changed(
            self._transport,
            sandbox,
            lambda: attach_policy.asyncio_detailed(_id(sandbox), client=self._transport.api, body=body),
        )

    async def detach(self, sandbox: SandboxRef) -> SandboxInfo:
        """Take the sandbox's policy away, which leaves it the daemon's default."""
        return await _changed(
            self._transport, sandbox, lambda: detach_policy.asyncio_detailed(_id(sandbox), client=self._transport.api)
        )


class AsyncSecrets:
    """Secrets by name. The SDK sends a value and never reads one back."""

    def __init__(self, transport: AsyncTransport) -> None:
        self._transport = transport

    async def set(
        self,
        name: str,
        *,
        value: str,
        destinations: Sequence[str] | None = None,
        placeholder: str | None = None,
    ) -> SecretInfo:
        """Store the secret, or replace its value. A sandbox sees only the placeholder, and the proxy puts the value in;
        the SDK never reads the value back."""
        body = models.SecretRequest(
            value=value,
            destinations=UNSET if destinations is None else builtins.list(destinations),
            placeholder=UNSET if placeholder is None else placeholder,
        )
        record = await self._transport.answer(
            models.Secret, lambda: put_secret.asyncio_detailed(name, client=self._transport.api, body=body)
        )
        return _types.secret_info(record)

    async def list(self) -> SecretList:
        secrets: builtins.list[SecretInfo] = []
        warnings: dict[str, None] = {}
        async for page in self._transport.pages(
            models.SecretsResponse,
            lambda cursor: list_secrets.asyncio_detailed(client=self._transport.api, cursor=cursor),
        ):
            secrets.extend(_types.secret_info(record) for record in page.secrets)
            warnings.update(dict.fromkeys(_types.warning_lines(page.warnings)))
        return SecretList(secrets, builtins.list(warnings))

    async def remove(self, name: str, *, force: bool = False) -> None:
        """Remove a secret no sandbox holds; force removes it anyway, and a grant left redeems nothing."""

        await self._transport.send(
            lambda: remove_secret.asyncio_detailed(name, client=self._transport.api, force=force or UNSET)
        )

    async def grant(
        self, sandbox: SandboxRef, name: str, *, env: str | None = None, no_env: bool = False
    ) -> SandboxInfo:
        """env names the placeholder variable. Only no_env works on a running or paused sandbox behind the proxy."""
        body = models.GrantRequest(env=env or UNSET, no_env=no_env or UNSET) if env or no_env else UNSET
        return await _changed(
            self._transport,
            sandbox,
            lambda: grant_secret.asyncio_detailed(_id(sandbox), name, client=self._transport.api, body=body),
        )

    async def ungrant(self, sandbox: SandboxRef, name: str) -> SandboxInfo:
        """Take the secret from the sandbox; the sandbox must not be running, unless the grant set no variable."""
        return await _changed(
            self._transport,
            sandbox,
            lambda: ungrant_secret.asyncio_detailed(_id(sandbox), name, client=self._transport.api),
        )


class AsyncSSHKeys:
    """The ssh keys sandboxes log in to servers with. No call answers with a private key."""

    def __init__(self, transport: AsyncTransport) -> None:
        self._transport = transport

    async def create(self, name: str) -> SSHKeyInfo:
        """Make a key on the host. Put its public_key on the servers, then allow each one."""
        body = models.CreateSSHKeyRequest(name=name)
        record = await self._transport.answer(
            models.SSHKeyView, lambda: create_ssh_key.asyncio_detailed(client=self._transport.api, body=body)
        )
        return _types.ssh_key_info(record)

    async def set(self, name: str, private_key: str, *, force: bool = False) -> SSHKeyInfo:
        """Store a private key you have, or replace one once every server it is allowed on takes the new key;
        force skips that check."""
        body = models.SSHKeyRequest(private_key=private_key, force=force or UNSET)
        record = await self._transport.answer(
            models.SSHKeyView, lambda: put_ssh_key.asyncio_detailed(name, client=self._transport.api, body=body)
        )
        return _types.ssh_key_info(record)

    async def get(self, name: str) -> SSHKeyInfo:
        record = await self._transport.answer(
            models.SSHKeyView, lambda: get_ssh_key.asyncio_detailed(name, client=self._transport.api)
        )
        return _types.ssh_key_info(record)

    async def list(self) -> SSHKeyList:
        keys: builtins.list[SSHKeyInfo] = []
        warnings: dict[str, None] = {}
        async for page in self._transport.pages(
            models.SshKeysResponse,
            lambda cursor: list_ssh_keys.asyncio_detailed(client=self._transport.api, cursor=cursor),
        ):
            keys.extend(_types.ssh_key_info(record) for record in page.ssh_keys)
            warnings.update(dict.fromkeys(_types.warning_lines(page.warnings)))
        return SSHKeyList(keys, builtins.list(warnings))

    async def remove(self, name: str, *, force: bool = False) -> None:
        """Remove a key no sandbox holds; force removes it anyway and ends the connections made with it."""
        await self._transport.send(
            lambda: remove_ssh_key.asyncio_detailed(name, client=self._transport.api, force=force or UNSET)
        )

    async def scan(self, host: str, port: int | None = None) -> SSHHostKey:
        """Ask a server for its host key. Check that it is the right server before you pass the key to allow."""
        body = models.SSHHostRequest(host=host, port=port or UNSET)
        record = await self._transport.answer(
            models.SSHHostKey, lambda: scan_ssh_host_key.asyncio_detailed(client=self._transport.api, body=body)
        )
        return SSHHostKey(host_key=record.host_key, fingerprint=record.fingerprint)

    async def allow(self, name: str, *, user: str, host: str, host_key: str, port: int | None = None) -> SSHKeyInfo:
        """Log in to the server and store it only when that works. host_key is the server's public key or its
        SHA256: fingerprint; port is 22 when None."""
        body = models.SSHServerRequest(user=user, host=host, host_key=host_key, port=port or UNSET)
        record = await self._transport.answer(
            models.SSHKeyView, lambda: allow_ssh_server.asyncio_detailed(name, client=self._transport.api, body=body)
        )
        return _types.ssh_key_info(record)

    async def disallow(self, name: str, *, user: str, host: str, port: int | None = None) -> SSHKeyInfo:
        """Take the server off the key and end the connections open to it."""
        body = models.SSHLogin(user=user, host=host, port=port or UNSET)
        record = await self._transport.answer(
            models.SSHKeyView,
            lambda: disallow_ssh_server.asyncio_detailed(name, client=self._transport.api, body=body),
        )
        return _types.ssh_key_info(record)

    async def grant(self, sandbox: SandboxRef, name: str) -> SandboxInfo:
        """Let the sandbox log in with the key at once, running or not."""
        return await _changed(
            self._transport,
            sandbox,
            lambda: grant_ssh_key.asyncio_detailed(_id(sandbox), name, client=self._transport.api),
        )

    async def ungrant(self, sandbox: SandboxRef, name: str) -> SandboxInfo:
        """Take the key off the sandbox and end the connections it made with it."""
        return await _changed(
            self._transport,
            sandbox,
            lambda: ungrant_ssh_key.asyncio_detailed(_id(sandbox), name, client=self._transport.api),
        )


class AsyncSandboxSecrets:
    """The secrets one sandbox owns: another sandbox may use the same name and placeholder, and each goes with its
    sandbox. The SDK sends a value and never reads one back."""

    def __init__(self, transport: AsyncTransport) -> None:
        self._transport = transport

    async def set(
        self,
        sandbox: SandboxRef,
        name: str,
        *,
        value: str,
        destinations: Sequence[str] | None = None,
        placeholder: str | None = None,
        env: str | None = None,
        no_env: bool = False,
    ) -> SandboxSecretInfo:
        """Store or rotate the secret; a new value or destinations take effect at once in any state."""
        body = sandbox_secret_body(value, destinations, placeholder, env, no_env)
        record = await self._transport.answer(
            models.SecretInfo,
            lambda: set_sandbox_secret.asyncio_detailed(_id(sandbox), name, client=self._transport.api, body=body),
        )
        return _types.sandbox_secret_info(record)

    async def list(self, sandbox: SandboxRef) -> builtins.list[SandboxSecretInfo]:
        """The sandbox's own secrets and its grants, never a value."""
        page = await self._transport.answer(
            models.SandboxSecretsResponse,
            lambda: list_sandbox_secrets.asyncio_detailed(_id(sandbox), client=self._transport.api),
        )
        return [_types.sandbox_secret_info(record) for record in page.secrets]

    async def remove(self, sandbox: SandboxRef, name: str) -> SandboxInfo:
        """Delete the sandbox's own secret, or ungrant a host one; a name the sandbox does not hold changes nothing."""
        return await _changed(
            self._transport,
            sandbox,
            lambda: ungrant_secret.asyncio_detailed(_id(sandbox), name, client=self._transport.api),
        )


class AsyncSnapshots:
    """Snapshots of stopped sandboxes, which create(snapshot=) makes new sandboxes from."""

    def __init__(self, transport: AsyncTransport) -> None:
        self._transport = transport

    async def create(self, sandbox: SandboxRef, *, name: str | None = None) -> Snapshot:
        """Copy a stopped sandbox's files into a snapshot that outlives it."""
        body = models.SnapshotRequest(sandbox=_id(sandbox), name=name or UNSET)
        record = await self._transport.answer(
            models.Snapshot,
            lambda: create_snapshot.asyncio_detailed(client=self._transport.api, body=body),
            self._transport.read_bound(None),
        )
        return _types.snapshot(record)

    async def list(self) -> builtins.list[Snapshot]:
        records = await self._transport.listed(
            models.SnapshotsResponse,
            lambda cursor: list_snapshots.asyncio_detailed(client=self._transport.api, cursor=cursor),
            lambda page: page.snapshots,
        )
        return [_types.snapshot(record) for record in records]

    async def inspect(self, ref: str) -> Snapshot:
        """Return a snapshot by id or name."""
        record = await self._transport.answer(
            models.Snapshot, lambda: get_snapshot.asyncio_detailed(ref, client=self._transport.api)
        )
        return _types.snapshot(record)

    async def remove(self, ref: str) -> None:
        await self._transport.send(lambda: remove_snapshot.asyncio_detailed(ref, client=self._transport.api))


def _id(sandbox: SandboxRef) -> str:
    return sandbox.id if isinstance(sandbox, AsyncSandbox) else sandbox


async def _changed(transport: AsyncTransport, sandbox: SandboxRef, call: AsyncCall) -> SandboxInfo:
    """Send a change to a sandbox's record, and keep a handle's info current with the answer."""
    info = _types.sandbox_info(await transport.answer(models.Sandbox, call))
    if isinstance(sandbox, AsyncSandbox):
        sandbox.info = info
    return info
