#!/usr/bin/env python3
"""Generate the terminal mascot frames from the Bronto logo.

Traces assets/logomark.png onto a grid of square pixels and writes
internal/cli/mascot_frames.go. Each pixel is one of four kinds: ' '
background, 'y' hide, 'o' facet, 'k' outline. The Go renderer stacks two
pixel rows into one terminal row with half-block glyphs (▀ ▄ █), so a
pixel is one column wide and half a row tall, which keeps it square.

Why not trace the logo's own black lines? They are ~2% of the logo's
width, under one pixel at terminal sizes, so a plain downscale draws them
in some cells and drops them in others. Instead:

  1. classify every logo pixel (transparent / black / yellow / orange),
  2. drop the black, downscale yellow and orange by area coverage,
  3. fill the holes the interior lines leave behind,
  4. draw a fresh outline exactly one pixel wide around the figure,
  5. at the largest size only, put the interior (facet) lines back as
     pixels where a line covers enough of the cell. Below that size they
     turn into noise.

The logo is a Bronto trademark used with permission (see TRADEMARK.md);
it is NOT covered by the repo's MIT license. Regenerate, never hand-edit
the output:

    python3 scripts/logo2frames.py

Standard library only: the PNG is decoded with zlib.
"""
import os
import struct
import sys
import zlib

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(ROOT, "assets", "logomark.png")
OUT = os.path.join(ROOT, "internal", "cli", "mascot_frames.go")

# Widths in terminal columns (outline included). Heights follow from the
# logo's aspect ratio.
COLS = 59       # graze
COLS_SM = 37    # rumble's speech bubble
COLS_TINY = 23  # herd rain

# Pixel kinds in the classified source image.
EMPTY, BLACK, YELLOW, ORANGE = 0, 1, 2, 3

# Interior lines: a grid pixel becomes a line pixel when the logo's
# interior lines cover more than this share of it (largest size only).
LINE_COVERAGE = 0.15


def read_png(path):
    """Decode an 8-bit, non-interlaced RGB/RGBA PNG to (w, h, rows of RGBA)."""
    with open(path, "rb") as f:
        data = f.read()
    if data[:8] != b"\x89PNG\r\n\x1a\n":
        sys.exit(f"{path}: not a PNG")
    pos, idat, w = 8, b"", 0
    while pos < len(data):
        n, typ = struct.unpack(">I4s", data[pos:pos + 8])
        chunk = data[pos + 8:pos + 8 + n]
        pos += 12 + n
        if typ == b"IHDR":
            w, h, depth, ctype, _, _, interlace = struct.unpack(">IIBBBBB", chunk)
            if depth != 8 or ctype not in (2, 6) or interlace:
                sys.exit(f"{path}: need 8-bit RGB/RGBA, non-interlaced")
            bpp = 4 if ctype == 6 else 3
        elif typ == b"IDAT":
            idat += chunk
        elif typ == b"IEND":
            break
    raw = zlib.decompress(idat)
    stride = w * bpp
    rows, prev, i = [], bytearray(stride), 0
    for _ in range(h):
        ftype, line = raw[i], bytearray(raw[i + 1:i + 1 + stride])
        i += 1 + stride
        for x in range(stride):
            a = line[x - bpp] if x >= bpp else 0
            b = prev[x]
            c = prev[x - bpp] if x >= bpp else 0
            if ftype == 1:
                line[x] = (line[x] + a) & 0xFF
            elif ftype == 2:
                line[x] = (line[x] + b) & 0xFF
            elif ftype == 3:
                line[x] = (line[x] + (a + b) // 2) & 0xFF
            elif ftype == 4:
                p = a + b - c
                pa, pb, pc = abs(p - a), abs(p - b), abs(p - c)
                pred = a if pa <= pb and pa <= pc else (b if pb <= pc else c)
                line[x] = (line[x] + pred) & 0xFF
        rows.append([tuple(line[x:x + bpp]) + ((255,) if bpp == 3 else ())
                     for x in range(0, stride, bpp)])
        prev = line
    return w, h, rows


def classify(px):
    r, g, _, a = px
    if a < 128:
        return EMPTY
    if r < 90 and g < 90:
        return BLACK
    if r > 200 and g > 160:
        return YELLOW
    return ORANGE


def load_logo():
    """Classified logo, cropped to its opaque bounding box."""
    w, h, rows = read_png(SRC)
    kinds = [[classify(px) for px in row] for row in rows]
    ys = [y for y in range(h) if any(kinds[y])]
    xs = [x for x in range(w) if any(kinds[y][x] for y in ys)]
    return [row[xs[0]:xs[-1] + 1] for row in kinds[ys[0]:ys[-1] + 1]]


def box_filter(mask, k, grow):
    """Binary dilation (grow=True) or erosion of a 0/1 mask by a k×k square."""
    h, w = len(mask), len(mask[0])
    r = k // 2
    # 2D prefix sums make each window an O(1) lookup.
    ps = [[0] * (w + 1) for _ in range(h + 1)]
    for y in range(h):
        acc, row, above, out = 0, mask[y], ps[y], ps[y + 1]
        for x in range(w):
            acc += row[x]
            out[x + 1] = above[x + 1] + acc
    res = []
    for y in range(h):
        y0, y1 = max(0, y - r), min(h, y + r + 1)
        line = []
        for x in range(w):
            x0, x1 = max(0, x - r), min(w, x + r + 1)
            s = ps[y1][x1] - ps[y0][x1] - ps[y1][x0] + ps[y0][x0]
            line.append(1 if (s > 0 if grow else s == (y1 - y0) * (x1 - x0)) else 0)
        res.append(line)
    return res


def interior_lines(logo):
    """0/1 mask of the black pixels that are facet lines, not the outline."""
    fill = [[1 if k in (YELLOW, ORANGE) else 0 for k in row] for row in logo]
    # closing the colour fill bridges the thin interior lines; eroding it
    # again keeps away from the outer outline.
    inside = box_filter(box_filter(box_filter(fill, 21, True), 21, False), 9, False)
    return [[1 if logo[y][x] == BLACK and inside[y][x] else 0
             for x in range(len(logo[0]))] for y in range(len(logo))]


def coverage(mask_fn, logo, gw, gh):
    """Share of each grid pixel's source area for which mask_fn(kind, x, y) holds."""
    h, w = len(logo), len(logo[0])
    hit = [[0] * gw for _ in range(gh)]
    tot = [[0] * gw for _ in range(gh)]
    for y in range(h):
        gy = y * gh // h
        for x in range(w):
            gx = x * gw // w
            tot[gy][gx] += 1
            if mask_fn(logo[y][x], x, y):
                hit[gy][gx] += 1
    return [[hit[y][x] / tot[y][x] if tot[y][x] else 0 for x in range(gw)] for y in range(gh)]


def grid(logo, cols, lines=None):
    """Trace the logo onto a cols-wide pixel grid; return rows of cell kinds."""
    h, w = len(logo), len(logo[0])
    gw = cols - 2  # one outline pixel on each side
    gh = round(gw * h / w)
    sil = coverage(lambda k, x, y: k != EMPTY, logo, gw, gh)
    yel = coverage(lambda k, x, y: k == YELLOW, logo, gw, gh)
    ora = coverage(lambda k, x, y: k == ORANGE, logo, gw, gh)

    g = [[" "] * cols for _ in range(gh + 2)]
    for y in range(gh):
        for x in range(gw):
            if sil[y][x] < 0.5 or yel[y][x] + ora[y][x] < 0.225:
                continue
            g[y + 1][x + 1] = "y" if yel[y][x] >= ora[y][x] else "o"

    # Fill holes the dropped lines left: empty pixels not reachable from outside.
    H, W = len(g), cols
    outside, stack = set(), [(0, 0)]
    while stack:
        y, x = stack.pop()
        if (y, x) in outside or not (0 <= y < H and 0 <= x < W) or g[y][x] != " ":
            continue
        outside.add((y, x))
        stack += [(y + 1, x), (y - 1, x), (y, x + 1), (y, x - 1)]
    for y in range(H):
        for x in range(W):
            if g[y][x] == " " and (y, x) not in outside:
                g[y][x] = "y"

    # A 1-pixel outline: every empty pixel touching the figure.
    out = [row[:] for row in g]
    for y in range(H):
        for x in range(W):
            if g[y][x] == " " and any(
                    0 <= y + dy < H and 0 <= x + dx < W and g[y + dy][x + dx] != " "
                    for dy in (-1, 0, 1) for dx in (-1, 0, 1)):
                out[y][x] = "k"

    if lines is not None:
        lc = coverage(lambda k, x, y: lines[y][x] == 1, logo, gw, gh)
        for y in range(gh):
            for x in range(gw):
                if lc[y][x] > LINE_COVERAGE and out[y + 1][x + 1] in "yo":
                    out[y + 1][x + 1] = "k"

    rows = ["".join(row).rstrip() for row in out]
    while rows and not rows[0]:
        rows.pop(0)
    while rows and not rows[-1]:
        rows.pop()
    # Two pixel rows make one terminal row: pad to an even count at the top.
    if len(rows) % 2:
        rows.insert(0, "")
    return rows


def emit_var(body, name, doc, lines):
    body.append(doc)
    body.append("var " + name + " = []string{")
    for line in lines:
        body.append("\t" + gostr(line) + ",")
    body.append("}")
    body.append("")


def gostr(s):
    return '"' + s.replace("\\", "\\\\").replace('"', '\\"') + '"'


def main():
    logo = load_logo()
    full = grid(logo, COLS, lines=interior_lines(logo))
    small = grid(logo, COLS_SM)
    tiny = grid(logo, COLS_TINY)

    body = [
        "// Code generated by scripts/logo2frames.py from assets/logomark.png. DO NOT EDIT.",
        "//",
        "// The rendered figure is the Bronto logo, a trademark used with permission",
        "// (see TRADEMARK.md); it is NOT covered by this repository's MIT license.",
        "",
        "package cli",
        "",
    ]
    emit_var(body, "mascotFrame",
             "// mascotFrame is the full-size figure (graze). Each string is one row of\n"
             "// square pixels, each rune a pixel kind: ' ' background, 'y' hide,\n"
             "// 'o' facet, 'k' outline. Two pixel rows render as one terminal row.",
             full)
    emit_var(body, "mascotFrameSmall",
             "// mascotFrameSmall is the compact figure used by rumble's speech bubble.",
             small)
    emit_var(body, "mascotFrameTiny",
             "// mascotFrameTiny is the tiny figure used by the herd \"rain\".",
             tiny)

    with open(OUT, "w") as f:
        f.write("\n".join(body))
    print(f"wrote {OUT} (pixel rows: full {len(full)}, small {len(small)}, tiny {len(tiny)})")


if __name__ == "__main__":
    main()
