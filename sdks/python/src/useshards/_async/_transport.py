"""The one HTTPX client every call rides, the generated client over it, and every non-2xx answer as an APIError."""

from __future__ import annotations

import contextvars
import functools
from collections.abc import AsyncIterable, AsyncIterator, Callable, Sequence
from contextlib import asynccontextmanager
from typing import Any, Protocol, TypeVar

import httpx

from .._config import Settings
from .._generated.client import Client
from .._generated.types import UNSET, Response, Unset
from .._version import __version__
from .._wire import AsyncCall, AsyncFetch, connection_error
from ..errors import ProtocolError, ResponseTooLargeError, api_error

DEFAULT_TIMEOUT = 60.0
CHUNK = 1 << 20

M = TypeVar("M")
R = TypeVar("R")

# A generated call takes no timeout, so a call that waits on the guest leaves its bound here for the request hook.
_bound: contextvars.ContextVar[httpx.Timeout | None] = contextvars.ContextVar("useshards_timeout", default=None)
# The request extension that marks a body the caller streams, which max_response_bytes does not bound.
_STREAMED = "useshards_streamed"


class Page(Protocol):
    @property
    def next_(self) -> None | str: ...


P = TypeVar("P", bound=Page)


class AsyncTransport:
    def __init__(
        self, settings: Settings, timeout: float | None, transport: httpx.AsyncBaseTransport | None = None
    ) -> None:
        self.timeout = timeout
        self.max_response_bytes = settings.max_response_bytes
        self.http = httpx.AsyncClient(
            base_url=settings.base_url,
            transport=transport,
            # An encoded body decodes past max_response_bytes, and in one piece past any chunk, so none is asked for.
            headers={
                "Authorization": f"Bearer {settings.api_key}",
                "User-Agent": f"useshards-python/{__version__}",
                "Accept-Encoding": "identity",
            },
            verify=settings.verify,
            timeout=timeout,
            event_hooks={"request": [_bind], "response": [self._cap, _refuse]},
        )
        self.api = Client(base_url=settings.base_url).set_async_httpx_client(self.http)

    def read_bound(self, read: float | None) -> httpx.Timeout:
        """The client's timeout with its read bound replaced, for a call that waits on the guest."""
        return httpx.Timeout(self.timeout, read=read)

    async def send(self, call: AsyncCall, timeout: httpx.Timeout | None = None) -> Response[Any]:
        """Run a generated call; a dropped connection is a ShardConnectionError, an unreadable body a ProtocolError."""
        token = _bound.set(timeout)
        try:
            return await call()
        except httpx.TransportError as e:
            raise connection_error(e.request, e) from e
        except (KeyError, TypeError, ValueError) as e:
            raise ProtocolError(f"the daemon answered a body the SDK cannot read: {e!r}") from None
        finally:
            _bound.reset(token)

    async def answer(self, kind: type[M], call: AsyncCall, timeout: httpx.Timeout | None = None) -> M:
        """The model a generated call parsed from its 2xx answer."""
        parsed = (await self.send(call, timeout)).parsed
        if not isinstance(parsed, kind):
            raise ProtocolError(f"the daemon answered {type(parsed).__name__} where {kind.__name__} belongs")
        return parsed

    async def listed(self, kind: type[P], fetch: AsyncFetch, rows: Callable[[P], Sequence[R]]) -> list[R]:
        """Every row of a paged list, one page after another."""
        out: list[R] = []
        async for page in self.pages(kind, fetch):
            out.extend(rows(page))
        return out

    async def pages(self, kind: type[P], fetch: AsyncFetch) -> AsyncIterator[P]:
        cursor: str | Unset = UNSET
        while True:
            page = await self.answer(kind, functools.partial(fetch, cursor))
            yield page
            if not page.next_:
                return
            cursor = page.next_

    async def put(
        self,
        path: str,
        params: dict[str, str],
        content: bytes | AsyncIterable[bytes],
        size: int | None,
        timeout: httpx.Timeout | None = None,
    ) -> None:
        """A streamed body, chunked when size is None; the generated client takes a file it buffers, never a stream."""
        # A file put needs the length up front, since the guest lands exactly that many bytes.
        headers = {} if size is None else {"Content-Length": str(size)}
        request = self.http.build_request(
            "PUT",
            path,
            params=params,
            content=content,
            headers=headers,
            timeout=self.timeout if timeout is None else timeout,
        )
        try:
            await self.http.send(request)
        except httpx.TransportError as e:
            raise connection_error(request, e) from e

    @asynccontextmanager
    async def stream(self, path: str, params: dict[str, str]) -> AsyncIterator[httpx.Response]:
        """A GET whose body the caller reads as it arrives; the generated client buffers the whole body."""
        request = self.http.build_request("GET", path, params=params, extensions={_STREAMED: True})
        try:
            response = await self.http.send(request, stream=True)
        except httpx.TransportError as e:
            raise connection_error(request, e) from e
        try:
            yield response
        finally:
            await response.aclose()

    async def aclose(self) -> None:
        await self.http.aclose()

    async def _cap(self, response: httpx.Response) -> None:
        """Bound what the SDK reads of an answer into memory; a body the caller streams passes whole."""
        request, limit = response.request, self.max_response_bytes
        what = f"{request.method} {request.url.path}"
        encoding = response.headers.get("content-encoding", "identity").strip().lower()
        if encoding != "identity":
            raise ProtocolError(f"{what}: the daemon answered a {encoding} body, though the SDK asks for none")
        if response.is_success and request.extensions.get(_STREAMED):
            return
        length = response.headers.get("content-length", "")
        # A length the daemon declares up front is refused before a byte of it is read; a HEAD's names a body it
        # never sends.
        if request.method != "HEAD" and length.isdigit() and int(length) > limit:
            raise ResponseTooLargeError(what, limit)
        if not isinstance(response.stream, httpx.AsyncByteStream):
            raise TypeError(f"{what}: the answer has no stream this client reads")
        response.stream = _Capped(response.stream, what, limit)


class _Capped(httpx.AsyncByteStream):
    """A body that raises ResponseTooLargeError once it runs past limit bytes, before it holds them."""

    def __init__(self, stream: httpx.AsyncByteStream, what: str, limit: int) -> None:
        self._stream = stream
        self._what = what
        self._limit = limit
        self._size = 0

    async def __aiter__(self) -> AsyncIterator[bytes]:
        async for chunk in self._stream:
            self._size += len(chunk)
            if self._size > self._limit:
                raise ResponseTooLargeError(self._what, self._limit)
            yield chunk

    async def aclose(self) -> None:
        await self._stream.aclose()


async def body(response: httpx.Response) -> AsyncIterator[bytes]:
    """A streamed body as it arrives, a cut named as the dropped call it is."""
    try:
        async for chunk in response.aiter_bytes(CHUNK):
            yield chunk
    except httpx.TransportError as e:
        raise connection_error(response.request, e) from e


async def _bind(request: httpx.Request) -> None:
    timeout = _bound.get()
    if timeout is not None:
        request.extensions["timeout"] = timeout.as_dict()


async def _refuse(response: httpx.Response) -> None:
    """Raise every answer but a 2xx or a WebSocket upgrade, once the daemon's error body is in."""
    if response.is_success or response.status_code == 101:
        return
    await response.aread()
    raise api_error(response.status_code, response.content)
