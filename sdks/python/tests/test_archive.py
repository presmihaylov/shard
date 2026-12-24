from __future__ import annotations

import io
import itertools
import ntpath
import os
import posixpath
import stat
import tarfile
from pathlib import Path

import pytest

from useshards import _archive
from useshards.errors import ProtocolError, UnsafeArchiveError

Entry = tuple[tarfile.TarInfo, bytes]


def entry(name: str, kind: bytes = tarfile.REGTYPE, *, data: bytes = b"", mode: int = 0o644, link: str = "") -> Entry:
    info = tarfile.TarInfo(name)
    info.type = kind
    info.mode = mode
    info.linkname = link
    info.size = len(data) if kind == tarfile.REGTYPE else 0
    return info, data


def tar(*entries: Entry) -> io.BytesIO:
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w", format=tarfile.PAX_FORMAT) as t:
        for info, data in entries:
            t.addfile(info, io.BytesIO(data) if info.isreg() else None)
    out.seek(0)
    return out


def top(*rest: Entry) -> io.BytesIO:
    return tar(entry("top", tarfile.DIRTYPE, mode=0o750), *rest)


def unpacked(tmp_path: Path, source: io.BytesIO) -> Path:
    dst = tmp_path / "dst"
    dst.mkdir()
    _archive.unpack(source, str(dst), "top")
    return dst


def refused(tmp_path: Path, source: io.BytesIO, reason: str) -> Path:
    dst = tmp_path / "dst"
    dst.mkdir()
    with pytest.raises(UnsafeArchiveError, match=reason):
        _archive.unpack(source, str(dst), "top")
    return dst


def leftovers(dst: Path) -> list[str]:
    return [p.name for p in dst.rglob(".useshards-unpack-*")]


def test_round_trip(tmp_path: Path) -> None:
    source = tmp_path / "source"
    (source / "nested" / "deeper").mkdir(parents=True)
    (source / "top.txt").write_bytes(b"top\n")
    (source / "nested" / "deeper" / "leaf.sh").write_bytes(b"#!/bin/sh\n")
    (source / "nested" / "deeper" / "leaf.sh").chmod(0o750)
    (source / "nested" / "empty").write_bytes(b"")
    (source / "nested" / "link").symlink_to("deeper/leaf.sh")
    (source / "nested").chmod(0o711)
    packed = io.BytesIO()
    _archive.pack(str(source), "top", packed)
    packed.seek(0)
    dst = unpacked(tmp_path, packed)
    assert (dst / "top.txt").read_bytes() == b"top\n"
    assert (dst / "nested" / "empty").read_bytes() == b""
    assert stat.S_IMODE((dst / "nested" / "deeper" / "leaf.sh").stat().st_mode) == 0o750
    assert stat.S_IMODE((dst / "nested").stat().st_mode) == 0o711
    assert os.readlink(dst / "nested" / "link") == "deeper/leaf.sh"
    assert (dst / "nested" / "link").read_bytes() == b"#!/bin/sh\n"
    assert leftovers(dst) == []


def test_setid_dropped_sticky_kept(tmp_path: Path) -> None:
    dst = unpacked(
        tmp_path,
        top(entry("top/run", data=b"x", mode=0o6755), entry("top/shared", tarfile.DIRTYPE, mode=0o1777)),
    )
    assert stat.S_IMODE((dst / "run").stat().st_mode) == 0o755
    assert stat.S_IMODE((dst / "shared").stat().st_mode) == 0o1777


@pytest.mark.parametrize(
    ("name", "reason"),
    [
        ("top/../evil", "a .. component"),
        ("/top/evil", "an absolute name"),
        ("other/evil", "it is not under top"),
        ("top/a/..\\..\\evil", "a .. component"),
        ("top/a\\b/..\\..\\evil", "a .. component"),
        ("top/C:\\Windows\\evil", "a drive letter"),
        ("top/C:evil", "a drive letter"),
        ("top/\\\\server\\share\\evil", "an absolute name"),
        ("top/\\evil", "an absolute name"),
    ],
)
def test_names_refused(tmp_path: Path, name: str, reason: str) -> None:
    refused(tmp_path, top(entry(name, data=b"x")), reason)
    assert not (tmp_path / "evil").exists()


def test_refused_windows_name_makes_nothing(tmp_path: Path) -> None:
    dst = refused(tmp_path, tar(entry("top/a/b\\..\\..\\..\\evil/f", data=b"x")), "a .. component")
    assert list(dst.iterdir()) == []
    assert sorted(p.name for p in tmp_path.iterdir()) == ["dst"]


def test_nul_in_a_long_name_refused(tmp_path: Path) -> None:
    refused(tmp_path, top(entry("top/" + "a" * 120 + "\0evil", data=b"x")), "a NUL byte")


def test_nested_folder_still_unpacks(tmp_path: Path) -> None:
    colon = [] if os.name == "nt" else [entry("top/a/b/at 10:00.log", data=b"c")]
    dst = unpacked(
        tmp_path,
        top(entry("top/a/b/c.txt", data=b"deep"), *colon, entry("top/a/l", tarfile.SYMTYPE, link="b/../b/c.txt")),
    )
    assert (dst / "a" / "b" / "c.txt").read_bytes() == b"deep"
    assert (dst / "a" / "l").read_bytes() == b"deep"
    assert colon == [] or (dst / "a" / "b" / "at 10:00.log").read_bytes() == b"c"


_BACKSLASH = "a backslash, which Windows reads as a separator"
_COLON = "a colon, which Windows reads as a drive or a stream"


@pytest.mark.parametrize(
    ("name", "windows", "posix"),
    [
        ("a/b/c.txt", None, None),
        ("a\\b", _BACKSLASH, None),
        ("a/b:c", _COLON, None),
        ("a/C:\\x", _BACKSLASH, None),
        ("C:x", "a drive letter", "a drive letter"),
        ("\\\\server\\share", "an absolute name", "an absolute name"),
        ("a/..\\b", "a .. component", "a .. component"),
        ("a\0b", "a NUL byte", "a NUL byte"),
    ],
)
def test_windows_path_syntax(name: str, windows: str | None, posix: str | None) -> None:
    assert _archive._hostile(name, ntpath) == windows
    assert _archive._hostile(name, posixpath) == posix


@pytest.mark.parametrize(
    ("root", "at", "want"),
    [
        ("C:\\dst", "C:\\dst", True),
        ("C:\\dst", "C:\\dst\\a\\b", True),
        ("C:\\dst", "c:\\DST\\a", True),
        ("C:\\dst\\", "C:\\dst\\a", True),
        ("C:\\", "C:\\a", True),
        ("C:\\dst", "C:\\dst-evil\\x", False),
        ("C:\\dst", "C:\\dst\\..\\evil", False),
        ("C:\\dst", "D:\\dst\\a", False),
        ("C:\\dst", "\\\\server\\share\\dst\\a", False),
    ],
)
def test_inside_on_windows(root: str, at: str, want: bool) -> None:
    assert _archive._inside(root, at, ntpath) is want


def test_inside_on_posix() -> None:
    assert _archive._inside("/dst", "/dst/a", posixpath)
    assert not _archive._inside("/dst", "/DST/a", posixpath)
    assert not _archive._inside("/dst", "/dst-evil/a", posixpath)
    assert _archive._inside("/", "/a", posixpath)


@pytest.mark.parametrize("name", ["..\\..\\evil", "C:\\evil", "\\\\server\\share\\evil", "a\\..\\..\\evil"])
def test_windows_join_of_a_hostile_name_lands_outside(name: str) -> None:
    assert not _archive._inside("C:\\dst", ntpath.join("C:\\dst", name), ntpath)


@pytest.mark.parametrize(
    "target",
    [
        "/etc/passwd",
        "../outside",
        "a/../../outside",
        "..\\outside",
        "a\\../..\\outside",
        "C:\\Windows",
        "\\\\server\\share",
    ],
)
def test_symlink_that_leaves(tmp_path: Path, target: str) -> None:
    dst = refused(tmp_path, top(entry("top/link", tarfile.SYMTYPE, link=target)), "which leaves the destination")
    assert not (dst / "link").is_symlink()


@pytest.mark.parametrize(
    ("name", "target", "windows", "posix"),
    [
        ("a/l", "..\\b", False, False),
        ("a/l", "..\\..\\x", True, True),
        ("l", "c:x", True, True),
        ("l", "\\x", True, True),
        ("l", "ab:c", True, False),
        ("a/l", "b/c", False, False),
    ],
)
def test_symlink_target_on_each_host(name: str, target: str, windows: bool, posix: bool) -> None:
    assert _archive._leaves(name, target, ntpath) is windows
    assert _archive._leaves(name, target, posixpath) is posix


def test_symlink_chain_confined(tmp_path: Path) -> None:
    (tmp_path / "outside").write_bytes(b"secret")
    source = top(
        entry("top/here", tarfile.SYMTYPE, link="."),
        entry("top/escape", tarfile.SYMTYPE, link="here/../outside"),
    )
    dst = refused(tmp_path, source, "through another link")
    assert not (dst / "escape").is_symlink()
    assert (dst / "here").is_symlink()


def test_never_writes_through_a_symlink(tmp_path: Path) -> None:
    source = top(
        entry("top/sub", tarfile.DIRTYPE),
        entry("top/link", tarfile.SYMTYPE, link="sub"),
        entry("top/link/file", data=b"x"),
    )
    dst = refused(tmp_path, source, "under a symlink")
    assert not (dst / "sub" / "file").exists()


def test_hard_link_to_a_file_it_wrote(tmp_path: Path) -> None:
    dst = unpacked(tmp_path, top(entry("top/a", data=b"one"), entry("top/b", tarfile.LNKTYPE, link="top/a")))
    assert os.path.samefile(dst / "a", dst / "b")


@pytest.mark.parametrize("link", ["top/missing", "/etc/passwd", "top/../x", "top/..\\..\\x"])
def test_hard_link_refused(tmp_path: Path, link: str) -> None:
    refused(tmp_path, top(entry("top/b", tarfile.LNKTYPE, link=link)), "not a file earlier in the archive")


@pytest.mark.parametrize(
    ("kind", "reason"),
    [(tarfile.CHRTYPE, "a device node"), (tarfile.BLKTYPE, "a device node"), (tarfile.FIFOTYPE, "a fifo")],
)
def test_special_files_refused(tmp_path: Path, kind: bytes, reason: str) -> None:
    refused(tmp_path, top(entry("top/special", kind)), reason)


def test_only_a_directory_lands_at_the_destination(tmp_path: Path) -> None:
    refused(tmp_path, tar(entry("top", data=b"x")), "only a directory")


def test_directory_over_a_file_refused(tmp_path: Path) -> None:
    refused(tmp_path, top(entry("top/x", data=b"x"), entry("top/x", tarfile.DIRTYPE)), "something else already is")


def test_byte_cap(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(_archive, "MAX_BYTES", 4)
    dst = refused(tmp_path, top(entry("top/a", data=b"abc"), entry("top/b", data=b"de")), "runs past 4 bytes")
    assert leftovers(dst) == []


def test_negative_size_refused(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    # A patched tarfile (3.13.6, 3.14) stops at a negative size, so the reader hands one over as an old one did.
    read = tarfile.TarFile.next

    def negative(t: tarfile.TarFile) -> tarfile.TarInfo | None:
        member = read(t)
        if member is not None and member.name == "top/a":
            member.size = -1
        return member

    monkeypatch.setattr(tarfile.TarFile, "next", negative)
    dst = refused(tmp_path, top(entry("top/a"), entry("top/b", data=b"hello")), "a negative size")
    assert not (dst / "b").exists()
    assert leftovers(dst) == []


def test_occupied_temp_name_kept(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    dst = tmp_path / "dst"
    dst.mkdir()
    theirs = dst / ".useshards-unpack-taken"
    theirs.write_bytes(b"theirs")
    taken = itertools.cycle([True, False])
    fresh = itertools.count()
    monkeypatch.setattr(_archive, "token_hex", lambda _: "taken" if next(taken) else f"fresh{next(fresh)}")
    source = top(
        entry("top/a", data=b"hello"),
        entry("top/s", tarfile.SYMTYPE, link="a"),
        entry("top/h", tarfile.LNKTYPE, link="top/a"),
    )
    _archive.unpack(source, str(dst), "top")
    assert theirs.read_bytes() == b"theirs"
    assert (dst / "a").read_bytes() == b"hello"
    assert (dst / "s").read_bytes() == b"hello"
    assert (dst / "h").read_bytes() == b"hello"
    assert leftovers(dst) == [theirs.name]


def test_entry_cap(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(_archive, "MAX_ENTRIES", 2)
    refused(tmp_path, top(entry("top/a"), entry("top/b")), "runs past 2 entries")


def test_unreadable_tar(tmp_path: Path) -> None:
    dst = tmp_path / "dst"
    dst.mkdir()
    with pytest.raises(ProtocolError, match="cannot read"):
        _archive.unpack(io.BytesIO(b"not a tar" * 100), str(dst), "top")


def raw(kind: bytes, data: bytes = b"", name: str = "meta") -> bytes:
    info = tarfile.TarInfo(name)
    info.type = kind
    info.size = len(data)
    return info.tobuf(tarfile.USTAR_FORMAT) + data + bytes(-len(data) % tarfile.BLOCKSIZE)


def record(key: str, value: str) -> bytes:
    body = f" {key}={value}\n"
    length = len(body) + 1
    while len(f"{length}{body}") != length:
        length += 1
    return f"{length}{body}".encode()


def stream(*parts: bytes) -> io.BytesIO:
    return io.BytesIO(raw(tarfile.DIRTYPE, name="top") + b"".join(parts) + bytes(2 * tarfile.BLOCKSIZE))


PAX = raw(tarfile.XHDTYPE, record("comment", "c" * (600 << 10)))
GLOBAL = raw(tarfile.XGLTYPE, record("comment", "g" * (600 << 10)))


@pytest.mark.parametrize(
    "parts",
    [
        [PAX, PAX, raw(tarfile.REGTYPE, b"x", "top/a")],
        [GLOBAL, raw(tarfile.REGTYPE, b"x", "top/a"), GLOBAL, raw(tarfile.REGTYPE, b"y", "top/b")],
        [*[raw(tarfile.GNUTYPE_LONGNAME, b"top/a\0")] * 17, raw(tarfile.REGTYPE, b"x", "top/a")],
    ],
    ids=["one entry's headers", "global headers across entries", "a chain of headers"],
)
def test_extended_headers_past_their_bound_refused(tmp_path: Path, parts: list[bytes]) -> None:
    dst = tmp_path / "dst"
    dst.mkdir()
    with pytest.raises(ProtocolError, match="extended headers"):
        _archive.unpack(stream(*parts), str(dst), "top")


def test_extended_headers_within_their_bound_per_entry(tmp_path: Path) -> None:
    long = raw(tarfile.GNUTYPE_LONGNAME, b"top/" + b"n" * 200 + b"\0")
    dst = unpacked(tmp_path, stream(PAX, raw(tarfile.REGTYPE, b"x", "top/a"), PAX, long, raw(tarfile.REGTYPE, b"y")))
    assert sorted(p.name for p in dst.iterdir()) == ["a", "n" * 200]


def test_a_huge_extended_header_refused_before_it_is_read(tmp_path: Path) -> None:
    header = bytearray(raw(tarfile.XHDTYPE))
    header[124:136] = b"%011o\0" % (1 << 32)
    header[148:156] = b"        "
    header[148:156] = b"%06o\0 " % sum(header)
    dst = tmp_path / "dst"
    dst.mkdir()
    with pytest.raises(ProtocolError, match="extended headers"):
        _archive.unpack(stream(bytes(header)), str(dst), "top")


def test_gnu_sparse_refused(tmp_path: Path) -> None:
    refused(tmp_path, stream(raw(tarfile.GNUTYPE_SPARSE, b"", "top/s")), "GNU sparse")


def test_an_unpack_holds_one_entry_at_a_time(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    held: list[int] = []
    read = _archive._Tar.next

    def next(self: _archive._Tar) -> tarfile.TarInfo | None:
        held.append(len(self.members))
        return read(self)

    monkeypatch.setattr(_archive._Tar, "next", next)
    unpacked(tmp_path, top(*(entry(f"top/{i}", data=b"x") for i in range(50))))
    assert max(held) <= 1
