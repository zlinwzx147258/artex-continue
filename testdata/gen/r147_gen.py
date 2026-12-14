#!/usr/bin/env python3
"""R147/R152 fixture generator — the single, in-repo source of truth.

These fixtures used to live only in /tmp (with the scripts beside them), so every
full regression run degraded 12 assertions to SKIP whenever /tmp was wiped or the
machine was rebooted. This script is the durable copy: it regenerates the whole
corpus from code, so the corpus can never be "lost" again.

Merged from the historical /tmp generators (r147_gen3.py + r147_gen4.py +
r147_gen_fixtures.py) with three changes:

  * the 16 x mib_*.jpg files are NOT generated — no test reads them (16 MiB of
    dead weight in the old corpus);
  * output goes to ``testdata/r147_assets`` inside the repo by default, and the
    directory is git-ignored, so the build never grows (see testdata/gen/README.md);
  * encoding is written through a real temp file (PIL's two-pass JPEG encoder
    calls fileno(), which BytesIO lacks — that is why the v1/v2 scripts hung).

Every gate the probes exercise is structural, not byte-exact, so a regenerated
corpus keeps the same verdicts:

    5 MiB per-image cap ...... llm.MaxImageBytes        (sixmb_* must exceed it)
    5 MiB  -> 2 x ~6 MiB      6 MiB files, per-image cap is the only gate that fires
    16 MiB request budget ..... llm.MaxRequestImageBytes (16 x 1.5 MiB = 24 MiB)
    64 Mpx / dim cap .......... flat_8000.png = 8000x8000, bomb_30000.png = 30000x30000
    20-image count cap ........ n_00..n_20.jpg = 21 files

Usage:
    python testdata/gen/r147_gen.py                 # fill testdata/r147_assets
    python testdata/gen/r147_gen.py --out DIR       # explicit destination
    python testdata/gen/r147_gen.py --force         # re-encode existing files

Requires numpy + Pillow. It is resumable: files already on disk are kept unless
--force is given.
"""
from __future__ import annotations

import argparse
import os
import struct
import sys
import time
import zlib

try:
    import numpy as np
    from PIL import Image
except Exception as exc:  # noqa: BLE001 - report, do not traceback
    sys.stderr.write(
        "r147_gen: numpy and Pillow are required (%s).\n"
        "  install: python -m pip install numpy pillow\n" % exc
    )
    raise SystemExit(2)

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))  # testdata/gen/ -> repo root


# ---------------------------------------------------------------- png writers
def _png_chunk(typ: bytes, data: bytes) -> bytes:
    return (
        struct.pack(">I", len(data))
        + typ
        + data
        + struct.pack(">I", zlib.crc32(typ + data) & 0xFFFFFFFF)
    )


def gray_bomb_png(path: str, w: int, h: int, level: int = 6) -> int:
    """Hand-built grayscale PNG. Constant scanlines compress to almost nothing, so
    a 900-megapixel file stays far under the 5 MiB encoded cap -- exactly the R138
    'dimension bomb': legal to DecodeConfig, catastrophic to decode."""
    co = zlib.compressobj(level)
    row = b"\x00" + b"\x00" * w  # filter 0 + w gray bytes
    with open(path, "wb") as f:
        f.write(b"\x89PNG\r\n\x1a\n")
        f.write(_png_chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 0, 0, 0, 0)))
        idat = bytearray()
        for _ in range(h):
            idat += co.compress(row)
        idat += co.flush()
        f.write(_png_chunk(b"IDAT", bytes(idat)))
        f.write(_png_chunk(b"IEND", b""))
    return os.path.getsize(path)


def png_dims(path: str) -> tuple[int, int]:
    with open(path, "rb") as f:
        d = f.read(33)
    assert d[:8] == b"\x89PNG\r\n\x1a\n", "not a png: %s" % path
    return struct.unpack(">II", d[16:24])


# ------------------------------------------------------------- jpeg helpers
def save_target(arr, path: str, target: int, qs, tmp: str):
    """Encode through a real path so PIL's two-pass encoder gets a fileno(),
    keeping the quality whose encoded size is closest to `target`."""
    im = Image.fromarray(arr)
    best = None
    for q in qs:
        im.save(tmp, "JPEG", quality=q, subsampling=0)
        n = os.path.getsize(tmp)
        if best is None or abs(n - target) < abs(best[1] - target):
            best = (q, n)
            os.replace(tmp, path)
    if os.path.exists(tmp):
        os.remove(tmp)
    return best


# ------------------------------------------------------------------- corpus
def generate(out: str, force: bool) -> int:
    os.makedirs(out, exist_ok=True)
    tmp = os.path.join(out, "_encode_tmp.jpg")
    started = time.time()
    written = kept = 0

    def want(name: str) -> bool:
        """True when this file still needs to be (re)generated."""
        nonlocal written, kept
        p = os.path.join(out, name)
        if not force and os.path.exists(p) and os.path.getsize(p) > 0:
            kept += 1
            return False
        written += 1
        return True

    rng = np.random.default_rng(147)  # fixed seed -> reproducible corpus

    # --- S2: one 4K photo-like JPEG, ~1 MB encoded -------------------------
    if want("4k_3840x2160.jpg"):
        w, h = 3840, 2160
        yy, xx = np.mgrid[0:h, 0:w]
        base = (xx * 255 // w).astype(np.uint8)
        img = np.dstack(
            [
                (base * 0.7 + (yy * 120 // h)).astype(np.uint8),
                (base * 0.4 + 90).astype(np.uint8),
                (255 - base).astype(np.uint8),
            ]
        )
        img = np.clip(
            img.astype(np.int16) + rng.integers(-18, 19, (h, w, 3), dtype=np.int16),
            0,
            255,
        ).astype(np.uint8)
        q, n = save_target(img, os.path.join(out, "4k_3840x2160.jpg"), 1_000_000,
                           range(60, 96, 2), tmp)
        print("  4k_3840x2160.jpg  3840x2160 %.2f Mpx q=%d %d B" % (h * w / 1e6, q, n))

    # --- S4 / adapter parity: two ~2 MB images (4 MB total << 16 MiB) ------
    w2, h2 = 1920, 1440
    for tag, off in (("a", 0), ("b", 13)):
        name = "img2mb_%s.jpg" % tag
        if not want(name):
            continue
        src = np.clip(
            rng.integers(0, 256, (h2, w2, 3), dtype=np.int16) + off, 0, 255
        ).astype(np.uint8)
        q, n = save_target(src, os.path.join(out, name), 2_000_000, range(40, 96, 2), tmp)
        print("  %s  1920x1440 q=%d %d B" % (name, q, n))

    # --- S7 / S7Structure: 21 small images (beats the 20-image count cap) --
    for i in range(21):
        name = "n_%02d.jpg" % i
        if not want(name):
            continue
        src = np.clip(
            rng.integers(0, 256, (96, 96, 3), dtype=np.int16) + i * 7, 0, 255
        ).astype(np.uint8)
        Image.fromarray(src).save(os.path.join(out, name), "JPEG", quality=88)

    # --- S8: 16 x 1.5 MiB. Each passes the 5 MiB per-image cap, but 24 MiB >
    #         16 MiB, so the per-request BYTE budget is the only gate that fires.
    for i in range(16):
        name = "big_%02d.jpg" % i
        if not want(name):
            continue
        arr = np.clip(
            rng.integers(0, 256, (960, 1280, 3), dtype=np.int16) + i, 0, 255
        ).astype(np.uint8)
        q, n = save_target(arr, os.path.join(out, name), 1_572_864, range(40, 96, 2), tmp)

    # --- S8b: 2 x ~6 MiB, deliberately over the 5 MiB per-image cap --------
    for tag in ("a", "b"):
        name = "sixmb_%s.jpg" % tag
        if not want(name):
            continue
        arr = np.clip(
            rng.integers(0, 256, (2000, 2000, 3), dtype=np.int16) + (0 if tag == "a" else 5),
            0,
            255,
        ).astype(np.uint8)
        q, n = save_target(arr, os.path.join(out, name), 6 * 1024 * 1024,
                           range(60, 100, 1), tmp)
        print("  %s  2000x2000 q=%d %d B (%.2f MiB)" % (name, q, n, n / 1048576))

    # --- S3: exactly 8000x8000 = 64.0 Mpx, the R83 must-pass geometry ------
    if want("flat_8000.png"):
        n = gray_bomb_png(os.path.join(out, "flat_8000.png"), 8000, 8000)
        print("  flat_8000.png  8000x8000 = 64.0 Mpx %d B" % n)

    # --- S6: 30000x30000 dimension bomb, legal container, 900 Mpx ----------
    if want("bomb_30000.png"):
        n = gray_bomb_png(os.path.join(out, "bomb_30000.png"), 30000, 30000)
        print("  bomb_30000.png  30000x30000 = 900.0 Mpx %d B" % n)

    # ------------------------------------------------------------ verify
    print("\n--- verify (%d written, %d already present) ---" % (written, kept))
    for f in ("bomb_30000.png", "flat_8000.png"):
        ww, hh = png_dims(os.path.join(out, f))
        print("  %-20s %dx%d = %.1f Mpx %d B"
              % (f, ww, hh, ww * hh / 1e6, os.path.getsize(os.path.join(out, f))))
    for f in ("4k_3840x2160.jpg", "img2mb_a.jpg", "sixmb_a.jpg", "big_00.jpg"):
        im = Image.open(os.path.join(out, f))
        print("  %-20s %-12s %d B" % (f, "%dx%d" % im.size, os.path.getsize(os.path.join(out, f))))

    big_total = sum(
        os.path.getsize(os.path.join(out, "big_%02d.jpg" % i)) for i in range(16)
    )
    total = 0
    n_files = 0
    for root, _dirs, files in os.walk(out):
        for f in files:
            total += os.path.getsize(os.path.join(root, f))
            n_files += 1
    print("  16 x big_* total = %.2f MiB (budget cap is 16 MiB)" % (big_total / 1048576))
    print("  corpus: %d files, %.1f MiB, %.1fs"
          % (n_files, total / 1048576, time.time() - started))
    return 0


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description="Generate the R147/R152 fixture corpus.")
    ap.add_argument("--out", default=os.environ.get("ARTEX_R147_ASSETS")
                    or os.path.join(REPO, "testdata", "r147_assets"),
                    help="destination directory (default: <repo>/testdata/r147_assets)")
    ap.add_argument("--force", action="store_true",
                    help="re-encode files that already exist")
    a = ap.parse_args(argv)
    out = os.path.abspath(a.out)
    print("r147_gen: %s -> %s" % (os.path.basename(__file__), out))
    return generate(out, a.force)


if __name__ == "__main__":
    raise SystemExit(main())
