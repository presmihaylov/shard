from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.create_ssh_key_request import CreateSSHKeyRequest
from ...models.error import Error
from ...models.ssh_key_view import SSHKeyView
from ...types import UNSET, Response


def _get_kwargs(
    *,
    body: CreateSSHKeyRequest,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v0/ssh-keys",
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Error | SSHKeyView:
    if response.status_code == 201:
        response_201 = SSHKeyView.from_dict(response.json())

        return response_201

    response_default = Error.from_dict(response.json())

    return response_default


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[Error | SSHKeyView]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreateSSHKeyRequest,
) -> Response[Error | SSHKeyView]:
    """Make an ssh key on the host and answer its public half"""

    kwargs = _get_kwargs(
        body=body,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    *,
    client: AuthenticatedClient | Client,
    body: CreateSSHKeyRequest,
) -> Error | SSHKeyView | None:
    """Make an ssh key on the host and answer its public half"""

    return sync_detailed(
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreateSSHKeyRequest,
) -> Response[Error | SSHKeyView]:
    """Make an ssh key on the host and answer its public half"""

    kwargs = _get_kwargs(
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    body: CreateSSHKeyRequest,
) -> Error | SSHKeyView | None:
    """Make an ssh key on the host and answer its public half"""

    return (
        await asyncio_detailed(
            client=client,
            body=body,
        )
    ).parsed
