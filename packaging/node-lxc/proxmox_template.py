# SPDX-License-Identifier: MPL-2.0
"""Record-preserving archive assembly for the unprivileged Proxmox template."""
from __future__ import annotations

import gzip
import hashlib
import lzma
import posixpath
import tarfile
from dataclasses import dataclass
from pathlib import Path
from typing import BinaryIO

SCHEMA = "carbonpanel.node-lxc.proxmox-template/v2"
ARCHIVE = "rootfs.tar.gz"
TOOLS = {
    "carbon-node": "usr/local/bin/carbon-node",
    "carbon-node-installer": "usr/local/bin/carbon-node-installer",
}
DEVICES = {
    "dev/console": (5, 1), "dev/full": (1, 7), "dev/null": (1, 3),
    "dev/ptmx": (5, 2), "dev/random": (1, 8), "dev/tty": (5, 0),
    "dev/urandom": (1, 9), "dev/zero": (1, 5),
}
OMITTED_DEVICES = {name: list(device) for name, device in DEVICES.items()}
REGULAR_TYPES = (tarfile.REGTYPE, tarfile.AREGTYPE)
COPY_CHUNK = 1024 * 1024


@dataclass
class Layout:
    kinds: dict[str, bytes]
    omitted_ranges: list[tuple[int, int]]
    records_end: int
    tool_digests: dict[str, str]


def member_name(name: str) -> str:
    # These names are for native POSIX tar. Canonical's systemd units can
    # contain literal backslashes, and the builder never extracts members.
    if not name or name.startswith("/") or "\0" in name or ".." in name.split("/"):
        raise ValueError(f"unsafe tar member: {name!r}")
    return posixpath.normpath(name)


def check_symlink(name: str, destination: str) -> None:
    if not destination or "\0" in destination:
        raise ValueError(f"unsafe symbolic link: {name}")
    # Absolute links are evaluated at the guest root. Relative links such as
    # etc/os-release -> ../usr/lib/os-release must stay within that root.
    depth = 0 if destination.startswith("/") else name.count("/")
    for part in destination.split("/"):
        if part == "..":
            depth -= 1
        elif part not in ("", "."):
            depth += 1
        if depth < 0:
            raise ValueError(f"symbolic link leaves the guest root: {name}")


def check_amd64_elf(header: bytes, name: str) -> None:
    if (len(header) != 64 or header[:7] != b"\x7fELF\x02\x01\x01" or header[7] not in (0, 3)
            or header[16:18] not in (b"\x02\x00", b"\x03\x00")
            or header[18:20] != b"\x3e\x00" or header[20:24] != b"\x01\x00\x00\x00"):
        raise ValueError(f"not an AMD64 ELF executable: {name}")


def inspect_archive(path: Path, *, upstream: bool) -> Layout:
    kinds: dict[str, bytes] = {}
    removed: dict[str, tuple[int, int]] = {}
    tool_digests: dict[str, str] = {}
    end = 0
    with tarfile.open(path, "r|xz" if upstream else "r|gz") as archive:
        for member in archive:
            name = member_name(member.name)
            if name in kinds:
                raise ValueError(f"duplicate tar member: {name}")
            if name == "." and not member.isdir():
                raise ValueError("the archive root must be a directory")
            if archive.pax_headers or member.issparse():
                raise ValueError(f"unsupported global or sparse tar metadata: {name}")
            kinds[name] = member.type
            end = archive.offset
            if member.ischr() and upstream and DEVICES.get(name) == (member.devmajor, member.devminor):
                if member.size != 0:
                    raise ValueError(f"static device has payload bytes: {name}")
                removed[name] = (member.offset, end)
            elif member.issym():
                check_symlink(name, member.linkname)
            elif member.islnk():
                target = member_name(member.linkname)
                if target == name or kinds.get(target) not in (*REGULAR_TYPES, tarfile.LNKTYPE):
                    raise ValueError(f"hard link target is not a preceding regular file: {name}")
            elif member.type not in (*REGULAR_TYPES, tarfile.DIRTYPE):
                raise ValueError(f"unexpected special tar member: {name}")

            if name in (*TOOLS.values(), "usr/bin/bash"):
                if name != "usr/bin/bash" and upstream:
                    raise ValueError(f"source conflicts with managed executable: {name}")
                if member.type not in REGULAR_TYPES or (name != "usr/bin/bash" and
                        (member.uid, member.gid, member.mode) != (0, 0, 0o755)):
                    raise ValueError(f"invalid executable entry: {name}")
                with archive.extractfile(member) as data:
                    header = data.read(64)
                    check_amd64_elf(header, name)
                    if name != "usr/bin/bash":
                        digest = hashlib.sha256(header)
                        for chunk in iter(lambda: data.read(COPY_CHUNK), b""):
                            digest.update(chunk)
                        tool_digests[name] = digest.hexdigest()

    # Check all paths after reading so that a link written later cannot turn
    # an earlier member into a write through an archive symlink.
    for name in kinds:
        parent = posixpath.dirname(name)
        while parent:
            if kinds.get(parent, tarfile.DIRTYPE) != tarfile.DIRTYPE:
                raise ValueError(f"tar member is beneath a non-directory: {name}")
            parent = posixpath.dirname(parent)
    if kinds.get("usr/bin/bash") not in REGULAR_TYPES or kinds.get("usr/local/bin") != tarfile.DIRTYPE:
        raise ValueError("missing AMD64 base executable or managed executable directory")
    if upstream and removed.keys() != DEVICES.keys():
        raise ValueError("upstream static device set differs from the qualified Proxmox set")
    if not upstream and tool_digests.keys() != set(TOOLS.values()):
        raise ValueError("missing managed template executable")
    return Layout(kinds, sorted(removed.values()), end, tool_digests)


def copy_range(source: BinaryIO, target: BinaryIO, size: int) -> None:
    if size < 0:
        raise ValueError("invalid upstream tar record range")
    while size:
        chunk = source.read(min(COPY_CHUNK, size))
        if not chunk:
            raise ValueError("truncated upstream tar record")
        target.write(chunk)
        size -= len(chunk)


def write_archive(source: Path, destination: Path, base: Layout, binaries: dict[str, Path]) -> None:
    """Keep GNU/PAX records byte-for-byte except the reviewed device spans."""
    with (lzma.open(source, "rb") as raw,
          destination.open("xb") as output,
          gzip.GzipFile(filename="", fileobj=output, mode="wb", compresslevel=1, mtime=0) as compressed):
        position = 0
        for begin, end in base.omitted_ranges:
            copy_range(raw, compressed, begin - position)
            if len(raw.read(end - begin)) != end - begin:
                raise ValueError("truncated upstream device record")
            position = end
        copy_range(raw, compressed, base.records_end - position)

        with tarfile.open(fileobj=compressed, mode="w|", format=tarfile.PAX_FORMAT) as overlay:
            for tool, name in TOOLS.items():
                with binaries[tool].open("rb") as executable:
                    member = tarfile.TarInfo(name)
                    member.size = binaries[tool].stat().st_size
                    member.mode = 0o755
                    overlay.addfile(member, executable)
