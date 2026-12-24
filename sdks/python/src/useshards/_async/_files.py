"""A sandbox's files: one file over /files, a directory as a tar over /archive, and every transfer streamed."""

from __future__ import annotations

import builtins
import errno
import functools
import json
import os
import posixpath
import stat
import tempfile
import threading
from collections.abc import AsyncGenerator, AsyncIterable, AsyncIterator, Mapping
from typing import IO

import httpx

from .. import _archive
from .._generated import models
from .._generated.api.files import delete_file, list_dir, make_dir, read_file, stat_file
from .._generated.types import UNSET, File
from .._types import FileEntry, FileInfo, file_entry, file_info
from .._wire import path as route
from ..errors import APIError, ProtocolError, ResponseTooLargeError, UnknownLengthError
from . import _backend
from ._transport import CHUNK, AsyncTransport, body

STAT_HEADER = "X-Shard-Stat"

LocalPath = str | os.PathLike[str]


class AsyncFiles:
    """The files of one sandbox. A sandbox path is absolute; a local path is on this host."""

    def __init__(self, transport: AsyncTransport, sandbox: str) -> None:
        self._transport = transport
        self._sandbox = sandbox

    async def read(self, path: str) -> bytes:
        """copy a file out of a running sandbox, and return its bytes"""
        file = await self._transport.answer(
            File, lambda: read_file.asyncio_detailed(self._sandbox, client=self._transport.api, path=path)
        )
        return file.payload.read()

    async def read_text(self, path: str, encoding: str = "utf-8") -> str:
        """copy a file out of a running sandbox, and return its text"""
        return (await self.read(path)).decode(encoding)

    async def write(
        self,
        path: str,
        data: str | bytes | IO[bytes],
        *,
        size: int | None = None,
        mode: int | None = None,
        parents: bool = False,
        user: str | None = None,
    ) -> None:
        """copy a file into a running sandbox, from a str, bytes or a binary stream"""
        if isinstance(data, str):
            data = data.encode()
        if isinstance(data, bytes):
            if size is not None and size != len(data):
                raise ValueError(f"write {path}: size={size}, but the data holds {len(data)} bytes")
            await self._put(path, data, len(data), mode=mode, parents=parents, user=user)
            return
        if size is not None:
            content = _exactly(data, size, f"write {path}", to_end=False)
            await self._put(path, content, size, mode=mode, parents=parents, user=user)
            return
        if not data.seekable():
            raise UnknownLengthError(f"write {path}: the data is a stream of unknown length, so pass size=")
        here = data.tell()
        size = data.seek(0, os.SEEK_END) - here
        data.seek(here)
        content = _exactly(data, size, f"write {path}", to_end=True)
        await self._put(path, content, size, mode=mode, parents=parents, user=user)

    async def stat(self, path: str) -> FileInfo:
        """Return the type, size, mode, owner and mtime of a sandbox path."""
        try:
            response = await self._transport.send(
                lambda: stat_file.asyncio_detailed(self._sandbox, client=self._transport.api, path=path)
            )
        except APIError as e:
            # A HEAD refusal carries no body, so the SDK names the path the daemon could not.
            raise type(e)(e.status, e.code, f"the daemon answered {e.status} to a stat of {path}") from None
        return _stat_of(response.headers, f"stat {path}")

    async def list(self, path: str) -> builtins.list[FileEntry]:
        """Return the entries of the directory at path, each with its own stat."""
        try:
            listing = await self._transport.answer(
                models.EntriesResponse,
                lambda: list_dir.asyncio_detailed(self._sandbox, client=self._transport.api, path=path),
            )
        except ResponseTooLargeError:
            raise
        except ProtocolError:
            # The daemon closes the JSON only once the guest sent every entry, so a cut listing never parses.
            raise ProtocolError(f"the daemon cut the listing of {path} short") from None
        return [file_entry(entry) for entry in listing.entries]

    async def mkdir(
        self, path: str, *, mode: int | None = None, parents: bool = False, user: str | None = None
    ) -> None:
        """Make a directory in the sandbox; parents makes the missing parents too."""
        body = models.MkdirRequest(
            path=path,
            mode=UNSET if mode is None else format(mode, "o"),
            parents=parents or UNSET,
            user=user or UNSET,
        )
        await self._transport.send(
            lambda: make_dir.asyncio_detailed(self._sandbox, client=self._transport.api, body=body)
        )

    async def remove(self, path: str, *, recursive: bool = False) -> None:
        """Delete a path in the sandbox; recursive deletes a directory and everything under it."""
        # A recursive remove waits on the guest for as long as the tree takes, so no bound cuts it.
        await self._transport.send(
            lambda: delete_file.asyncio_detailed(
                self._sandbox, client=self._transport.api, path=path, recursive=recursive or UNSET
            ),
            self._transport.read_bound(None),
        )

    async def upload(
        self,
        local: LocalPath,
        remote: str,
        *,
        mode: int | None = None,
        parents: bool = False,
        user: str | None = None,
    ) -> None:
        """copy a local file into a running sandbox"""
        source = os.fspath(local)
        with await _backend.offload(functools.partial(_reader, source)) as f:
            info = os.fstat(f.fileno())
            if not stat.S_ISREG(info.st_mode):
                raise UnknownLengthError(f"upload {source}: not a regular file, so its length is not known up front")
            content = _exactly(f, info.st_size, f"upload {source}", to_end=True)
            mode = stat.S_IMODE(info.st_mode) & 0o777 if mode is None else mode
            await self._put(remote, content, info.st_size, mode=mode, parents=parents, user=user)

    async def download(self, remote: str, local: LocalPath) -> None:
        """copy a file out of a running sandbox into a local file"""
        target = os.fspath(local)
        fd, tmp = tempfile.mkstemp(prefix=f".{os.path.basename(target)}.useshards-", dir=os.path.dirname(target) or ".")
        try:
            with os.fdopen(fd, "wb") as out:
                async with self._transport.stream(self._route("files"), {"path": remote}) as response:
                    info = _stat_of(response.headers, f"download {remote}")
                    await _spool(response, out)
                await _backend.offload(functools.partial(os.fsync, out.fileno()))
            os.chmod(tmp, info.mode & 0o777)
            os.replace(tmp, target)
        except BaseException:
            _discard(tmp)
            raise

    async def upload_dir(self, local: LocalPath, remote: str, *, user: str | None = None) -> None:
        """copy a local directory into a running sandbox"""
        source = os.fspath(local)
        parent, name = _split(remote)
        if not os.path.isdir(source):
            raise NotADirectoryError(errno.ENOTDIR, os.strerror(errno.ENOTDIR), source)
        params = {"path": parent}
        if user:
            params["user"] = user
        # The daemon streams the tar into the guest as it arrives, and the guest's unpack may outlast any bound.
        content = _packed(source, name)
        try:
            await self._transport.put(self._route("archive"), params, content, None, self._transport.read_bound(None))
        finally:
            # A daemon that answers before the tar ends leaves the pack blocked on a full pipe until this shuts it.
            await content.aclose()

    async def download_dir(self, remote: str, local: LocalPath) -> None:
        """copy a directory out of a running sandbox into a local directory"""
        _, name = _split(remote)
        target = os.path.abspath(local)
        # The whole tar is in before the unpack starts, so a cut never lands half a tree.
        with tempfile.TemporaryFile() as tar:
            async with self._transport.stream(self._route("archive"), {"path": posixpath.normpath(remote)}) as response:
                info = _stat_of(response.headers, f"download {remote}")
                if info.type != "dir":
                    raise NotADirectoryError(f"download {remote}: it is a {info.type}, not a directory")
                await _spool(response, tar)
            tar.seek(0)
            try:
                os.mkdir(target, 0o700)
                made = True
            except FileExistsError:
                made = False
            if not stat.S_ISDIR(os.lstat(target).st_mode):
                raise NotADirectoryError(errno.ENOTDIR, os.strerror(errno.ENOTDIR), target)
            await _backend.offload(functools.partial(_archive.unpack, tar, target, name))
        # A directory already there keeps its mode, so only one this call made takes the sandbox's.
        if made:
            os.chmod(target, info.mode & 0o777)

    async def _put(
        self,
        path: str,
        content: bytes | AsyncIterable[bytes],
        size: int,
        *,
        mode: int | None,
        parents: bool,
        user: str | None,
    ) -> None:
        params = {"path": path}
        if mode is not None:
            params["mode"] = format(mode, "o")
        if parents:
            params["parents"] = "true"
        if user:
            params["user"] = user
        await self._transport.put(self._route("files"), params, content, size)

    def _route(self, verb: str) -> str:
        return route("sandboxes", self._sandbox, verb)


async def _exactly(source: IO[bytes], size: int, what: str, *, to_end: bool) -> AsyncIterator[bytes]:
    """Send exactly size bytes, so the daemon never lands a file the source cut short, or with to_end one that grew."""
    left = size
    while left > 0:
        # The last read asks one byte more, so a source that grew fails before the daemon has every byte.
        want = left + 1 if to_end and left <= CHUNK else min(CHUNK, left)
        chunk = await _backend.offload(functools.partial(source.read, want))
        if len(chunk) > left:
            raise UnknownLengthError(f"{what}: the source grew past the {size} bytes it held at the start")
        if not chunk:
            raise UnknownLengthError(f"{what}: the source ended {left} bytes short of the {size} it held at the start")
        left -= len(chunk)
        yield chunk
    if not to_end:
        return
    extra = await _backend.offload(functools.partial(source.read, 1))
    if extra:
        raise UnknownLengthError(f"{what}: the source grew past the {size} bytes it held at the start")


async def _packed(source: str, name: str) -> AsyncGenerator[bytes, None]:
    """The tar of source as the pack writes it, so the first bytes go out before the walk ends."""
    r, w = os.pipe()
    failed: builtins.list[BaseException] = []

    def run() -> None:
        try:
            with open(w, "wb") as out:
                _archive.pack(source, name, out)
        except BaseException as e:
            failed.append(e)

    packer = threading.Thread(target=run, daemon=True)
    packer.start()
    try:
        while chunk := await _backend.offload(functools.partial(os.read, r, CHUNK)):
            yield chunk
    finally:
        # Shutting the read end fails a pack blocked on a full pipe, so the join returns.
        os.close(r)
        await _backend.offload(packer.join)
    if failed:
        raise failed[0]


async def _spool(response: httpx.Response, out: IO[bytes]) -> None:
    async for chunk in body(response):
        await _backend.offload(functools.partial(out.write, chunk))


def _stat_of(headers: Mapping[str, str], what: str) -> FileInfo:
    raw = headers.get(STAT_HEADER)
    if raw is None:
        raise ProtocolError(f"{what}: the daemon answered no {STAT_HEADER} header")
    try:
        record = json.loads(raw)
    except ValueError:
        raise ProtocolError(f"{what}: the daemon answered a {STAT_HEADER} header that is not JSON") from None
    return file_info(record)


def _split(remote: str) -> tuple[str, str]:
    """The sandbox directory a tar lands in or comes from, and the name of its top entry."""
    clean = posixpath.normpath(remote)
    name = posixpath.basename(clean)
    if not posixpath.isabs(clean) or name in ("", ".", ".."):
        raise ValueError(f"{remote!r} must be an absolute sandbox path below /")
    return posixpath.dirname(clean), name


def _reader(local: str) -> IO[bytes]:
    return open(local, "rb")


def _discard(tmp: str) -> None:
    try:
        os.remove(tmp)
    except FileNotFoundError:
        return
