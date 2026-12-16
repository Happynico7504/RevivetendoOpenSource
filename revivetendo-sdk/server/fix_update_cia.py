"""Make a makerom-built update CIA (category Patch, title 0004000E...) behave
like an official 3DS update: the update's NCCH keeps its own title id, but the
exheader must carry the BASE application's program id (3dbrew, Title
list/Patches). Otherwise the system ignores the installed update and keeps
running the base code.

Patches both program-id copies in the exheader (ARM11 local system
capabilities at +0x200 and its copy in the access descriptor at +0x600), then
recomputes the exheader hash in the NCCH header and the content hash plus the
content info record hash in the TMD. Signatures are left alone (Luma does not
check them).
"""
import hashlib
import struct
import sys


def align(x):
    return (x + 63) // 64 * 64


def fix_update_cia(src, dst):
    d = bytearray(open(src, "rb").read())
    hdr, cert, tik, tmd = struct.unpack_from("<I4xIII", d, 0)
    tmd_off = align(hdr) + align(cert) + align(tik)
    con_off = tmd_off + align(tmd)

    sig_type = struct.unpack_from(">I", d, tmd_off)[0]
    sig_len = {0x10003: 0x23C, 0x10004: 0x13C, 0x10005: 0x7C}[sig_type]
    th = tmd_off + 4 + sig_len
    title_id = struct.unpack_from(">Q", d, th + 0x4C)[0]
    if title_id >> 32 != 0x0004000E:
        sys.exit(f"not an update title: {title_id:016x}")
    base_id = (0x00040000 << 32) | (title_id & 0xFFFFFFFF)
    count = struct.unpack_from(">H", d, th + 0x9E)[0]
    if count != 1:
        sys.exit(f"expected one content, found {count}")
    info = th + 0xC4
    chunks = info + 0x900
    size = struct.unpack_from(">Q", d, chunks + 8)[0]

    ncch = con_off
    if d[ncch + 0x100:ncch + 0x104] != b"NCCH":
        sys.exit("content 0 is not an NCCH")
    exh = ncch + 0x200
    for off in (0x1C8, 0x200, 0x600):
        old = struct.unpack_from("<Q", d, exh + off)[0]
        if old != title_id:
            sys.exit(f"exheader +{off:#x}: unexpected program id {old:016x}")
        struct.pack_into("<Q", d, exh + off, base_id)
    d[ncch + 0x160:ncch + 0x180] = hashlib.sha256(d[exh:exh + 0x400]).digest()

    d[chunks + 0x10:chunks + 0x30] = hashlib.sha256(d[con_off:con_off + size]).digest()
    d[info + 4:info + 0x24] = hashlib.sha256(d[chunks:chunks + 0x30 * count]).digest()
    d[th + 0xA4:th + 0xC4] = hashlib.sha256(d[info:info + 0x24 * 64]).digest()

    open(dst, "wb").write(d)


if __name__ == "__main__":
    fix_update_cia(sys.argv[1], sys.argv[2])
