"""Pack a local directory as a tar, and unpack a sandbox's tar under a directory it never writes outside of."""

from __future__ import annotations

import errno
import os
import posixpath
import re
import shutil
import stat
import tarfile
from collections.abc import Callable
from secrets import token_hex
from types import ModuleType
from typing import IO, TypeVar

from .errors import ProtocolError, UnsafeArchiveError

# The Go client's caps, since a sandbox's tar is untrusted.
MAX_BYTES = 64 << 30
MAX_ENTRIES = 1 << 20
_CHUNK = 1 << 20
# The extended headers one entry may carry, which tarfile reads whole into memory before the entry.
_META_BYTES = 1 << 20
_META_HEADERS = 16
_META_TYPES = (
    tarfile.XHDTYPE,
    tarfile.XGLTYPE,
    tarfile.SOLARIS_XHDTYPE,
    tarfile.GNUTYPE_LONGNAME,
    tarfile.GNUTYPE_LONGLINK,
)
_CREATE = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_BINARY", 0)
_DRIVE = re.compile(r"[A-Za-z]:")

T = TypeVar("T")


def pack(source: str, name: str, out: IO[bytes]) -> None:
    """Write source as a tar whose top entry is name, a directory's entries in lexical order."""
    with tarfile.open(fileobj=out, mode="w|", format=tarfile.PAX_FORMAT) as tar:
        # The walk starts past a link the source names, as an open of a file follows one.
        tar.add(os.path.realpath(source), arcname=name)


def unpack(source: IO[bytes], dst: str, strip: str) -> None:
    """Land the tar under dst, the entry named strip at dst itself, by the rules of the Go client's unpack."""
    _Unpacker(dst, strip).run(source)


class _Unpacker:
    def __init__(self, dst: str, strip: str) -> None:
        self.dst = os.path.abspath(dst)
        self.real = os.path.realpath(dst)
        self.strip = strip
        self.bytes = 0
        # The regular files this unpack wrote, by identity, the only targets a hard link may name.
        self.files: dict[str, os.stat_result] = {}
        self.dirs: list[tuple[str, int]] = []
        self.links: list[tuple[str, str]] = []

    def run(self, source: IO[bytes]) -> None:
        try:
            self._entries(source)
        except BaseException as e:
            # A refused unpack leaves no link behind that leaves dst either.
            for err in self._confine():
                e.add_note(str(err))
            raise
        refused = self._confine()
        if refused:
            for err in refused[1:]:
                refused[0].add_note(str(err))
            raise refused[0]
        # Deepest first, so each directory's entries landed whatever its own mode is.
        for at, mode in reversed(self.dirs):
            os.chmod(at, mode)

    def _entries(self, source: IO[bytes]) -> None:
        try:
            with _Tar.open(fileobj=source, mode="r|", tarinfo=_Info) as tar:
                count = 0
                while (member := tar.next()) is not None:
                    if count >= MAX_ENTRIES:
                        raise UnsafeArchiveError(member.name, f"the archive runs past {MAX_ENTRIES} entries")
                    count += 1
                    self._entry(tar, member)
                    # tarfile keeps every entry it read, which a tar read once in order never looks at again.
                    tar.members.clear()
        except tarfile.TarError as e:
            raise ProtocolError(f"the sandbox sent a tar the SDK cannot read: {e}") from e

    def _entry(self, tar: tarfile.TarFile, member: tarfile.TarInfo) -> None:
        name = self._local(member.name)
        if name == "." and not member.isdir():
            raise UnsafeArchiveError(member.name, "only a directory can land at the destination itself")
        if member.isdir():
            return self._dir(name, member)
        if member.isreg():
            return self._file(name, member, tar)
        if member.issym():
            return self._symlink(name, member)
        if member.islnk():
            return self._hardlink(name, member)
        if member.ischr() or member.isblk():
            raise UnsafeArchiveError(member.name, "a device node")
        if member.isfifo():
            raise UnsafeArchiveError(member.name, "a fifo, which an unpack does not make")
        raise UnsafeArchiveError(member.name, f"the type {member.type!r}, which an unpack does not make")

    def _local(self, name: str) -> str:
        """The entry's name under dst: no absolute name or .. before the clean, no host's path syntax after strip."""
        if not name:
            raise UnsafeArchiveError(name, "an empty name")
        if name.startswith("/"):
            raise UnsafeArchiveError(name, "an absolute name")
        if ".." in name.split("/"):
            raise UnsafeArchiveError(name, "a .. component")
        clean = posixpath.normpath(name)
        if clean == self.strip:
            return "."
        prefix = self.strip + "/"
        if not clean.startswith(prefix):
            raise UnsafeArchiveError(name, f"it is not under {self.strip}")
        rest = clean[len(prefix) :]
        reason = _hostile(rest)
        if reason:
            raise UnsafeArchiveError(name, reason)
        return rest

    def _parent(self, name: str, entry: str) -> str:
        """Make name's directories as mkdir -p does, through no symlink, and answer the path name lands at."""
        if name == ".":
            return self.dst
        parts = name.split("/")
        target = os.path.join(self.dst, *parts)
        # The check comes before the first mkdir, so a name the platform reads otherwise makes nothing outside dst.
        if not _inside(self.dst, target):
            raise UnsafeArchiveError(entry, "it leaves the destination")
        at = self.dst
        for part in parts[:-1]:
            at = os.path.join(at, part)
            try:
                info = os.lstat(at)
            except FileNotFoundError:
                os.mkdir(at, 0o755)
                continue
            if stat.S_ISLNK(info.st_mode):
                raise UnsafeArchiveError(entry, "it sits under a symlink, which an unpack never writes through")
            if not stat.S_ISDIR(info.st_mode):
                raise NotADirectoryError(errno.ENOTDIR, os.strerror(errno.ENOTDIR), at)
        return target

    def _dir(self, name: str, member: tarfile.TarInfo) -> None:
        at = self._parent(name, member.name)
        try:
            # Only its owner can write it until the tree is in, so its entries land whatever its mode.
            os.mkdir(at, 0o700)
        except FileExistsError:
            if not stat.S_ISDIR(os.lstat(at).st_mode):
                raise UnsafeArchiveError(member.name, "a directory where something else already is") from None
            return
        self.dirs.append((at, _mode(member)))

    def _file(self, name: str, member: tarfile.TarInfo, tar: tarfile.TarFile) -> None:
        # A GNU base-256 size can be negative, which would wind the byte count back under the cap.
        if member.size < 0:
            raise UnsafeArchiveError(member.name, "a negative size")
        if member.size > MAX_BYTES - self.bytes:
            raise UnsafeArchiveError(member.name, f"the archive runs past {MAX_BYTES} bytes")
        self.bytes += member.size
        at = self._parent(name, member.name)
        data = tar.extractfile(member)
        if data is None:
            raise ProtocolError(f"the tar holds no data for the file {member.name!r}")
        tmp, fd = _fresh(at, lambda p: os.open(p, _CREATE, 0o600))
        try:
            with os.fdopen(fd, "wb") as out:
                shutil.copyfileobj(data, out, _CHUNK)
            os.chmod(tmp, _mode(member))
        except BaseException:
            _remove_temp(tmp)
            raise
        self._place(tmp, at, name, file=True)

    def _symlink(self, name: str, member: tarfile.TarInfo) -> None:
        if _leaves(name, member.linkname):
            raise UnsafeArchiveError(member.name, f"a symlink to {member.linkname!r}, which leaves the destination")
        at = self._parent(name, member.name)
        tmp = _fresh(at, lambda p: os.symlink(member.linkname, p))[0]
        self.links.append((at, member.name))
        self._place(tmp, at, name, file=False)

    def _hardlink(self, name: str, member: tarfile.TarInfo) -> None:
        refusal = UnsafeArchiveError(
            member.name, f"a hard link to {member.linkname!r}, which is not a file earlier in the archive"
        )
        try:
            target = self._local(member.linkname)
        except UnsafeArchiveError:
            raise refusal from None
        wrote = self.files.get(target)
        if wrote is None:
            raise refusal
        at = self._parent(name, member.name)
        tmp = _fresh(at, lambda p: os.link(os.path.join(self.dst, *target.split("/")), p))[0]
        # A filesystem that folds case lets a later entry spelled another way take the name.
        linked = os.lstat(tmp)
        if not stat.S_ISREG(linked.st_mode) or not os.path.samestat(wrote, linked):
            _remove_temp(tmp)
            raise UnsafeArchiveError(
                member.name, f"a hard link to {member.linkname!r}, which no longer names the file the archive wrote"
            )
        self._place(tmp, at, name, file=True)

    def _place(self, tmp: str, at: str, name: str, *, file: bool) -> None:
        """Rename the finished temp over the name, so a link already there is replaced and never followed."""
        try:
            os.replace(tmp, at)
        except BaseException:
            _remove_temp(tmp)
            raise
        if not file:
            self.files.pop(name, None)
            return
        self.files[name] = os.lstat(at)

    def _confine(self) -> list[Exception]:
        """Remove every new link that leaves dst through another one, which only the tree as written shows."""
        refused: list[Exception] = []
        for at, entry in self.links:
            if _inside(self.real, os.path.realpath(at)):
                continue
            refused.append(UnsafeArchiveError(entry, "a symlink that leaves the destination through another link"))
            try:
                os.remove(at)
            except OSError as e:
                refused.append(e)
        self.links = []
        return refused


class _Tar(tarfile.TarFile):
    """Counts the extended headers of the entry being read, and of the whole tar for global ones."""

    members: list[tarfile.TarInfo]
    meta_bytes = 0
    meta_headers = 0
    global_bytes = 0

    def bound(self, info: tarfile.TarInfo) -> None:
        if info.type == tarfile.GNUTYPE_SPARSE:
            raise UnsafeArchiveError(info.name, "a GNU sparse file, which an unpack does not make")
        if info.type not in _META_TYPES:
            self.meta_bytes = self.meta_headers = 0
            return
        self.meta_bytes += info.size
        self.meta_headers += 1
        if info.type == tarfile.XGLTYPE:
            self.global_bytes += info.size
        if self.meta_bytes > _META_BYTES or self.global_bytes > _META_BYTES or self.meta_headers > _META_HEADERS:
            raise ProtocolError(
                f"the sandbox sent a tar with more than {_META_BYTES} bytes or {_META_HEADERS} extended headers "
                "for one entry"
            )


class _Info(tarfile.TarInfo):
    """Refuses extended headers past their bound before tarfile reads them into memory."""

    def _proc_member(self, tar: _Tar) -> tarfile.TarInfo:
        tar.bound(self)
        # tarfile calls this private hook for each header it reads, and the stub leaves it out.
        info: tarfile.TarInfo = super()._proc_member(tar)  # type: ignore[misc]
        return info


def _hostile(name: str, flavour: ModuleType = os.path) -> str | None:
    """Why a name under dst is path syntax to some host, or None; Windows also reads a backslash or a colon anywhere."""
    if "\0" in name:
        return "a NUL byte"
    if name.startswith(("/", "\\")):
        return "an absolute name"
    if _DRIVE.match(name):
        return "a drive letter"
    if ".." in re.split(r"[\\/]", name):
        return "a .. component"
    if flavour.sep == "\\" and "\\" in name:
        return "a backslash, which Windows reads as a separator"
    if flavour.sep == "\\" and ":" in name:
        return "a colon, which Windows reads as a drive or a stream"
    return None


def _leaves(name: str, target: str, flavour: ModuleType = os.path) -> bool:
    """The lexical half of the link check: a root, a drive, a colon on Windows, or a .. past dst on either separator."""
    if "\0" in target or target.startswith(("/", "\\")) or _DRIVE.match(target):
        return True
    if flavour.sep == "\\" and ":" in target:
        return True
    resolved = posixpath.normpath(posixpath.join(posixpath.dirname(name), target.replace("\\", "/")))
    return resolved == ".." or resolved.startswith("../")


def _inside(root: str, at: str, flavour: ModuleType = os.path) -> bool:
    """Whether at is root or under it, through a trailing separator, in the host's case; another drive is outside."""
    base: str = flavour.normcase(flavour.abspath(root))
    full: str = flavour.normcase(flavour.abspath(at))
    return full == base or full.startswith(base.rstrip(flavour.sep) + flavour.sep)


def _mode(member: tarfile.TarInfo) -> int:
    # The host drops setuid and setgid, so a sandbox cannot hand it a set-id binary.
    return member.mode & (0o777 | stat.S_ISVTX)


def _fresh(at: str, make: Callable[[str], T]) -> tuple[str, T]:
    """A temp next to at that make creates and that was not there before, so a cleanup only removes its own."""
    while True:
        tmp = os.path.join(os.path.dirname(at), f".useshards-unpack-{token_hex(8)}")
        try:
            return tmp, make(tmp)
        except FileExistsError:
            continue


def _remove_temp(tmp: str) -> None:
    try:
        os.remove(tmp)
    except FileNotFoundError:
        return
