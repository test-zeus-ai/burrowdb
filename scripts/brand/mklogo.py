# Regenerates docs/assets/burrowdb-{light,dark,icon}.svg: the bDB element tile and wordmark as outlines.
#   pip install fonttools brotli && python scripts/brand/mklogo.py docs/assets docs/assets/burrowdb-light.svg
import re, sys
from fontTools.ttLib import TTFont
from fontTools.pens.svgPathPen import SVGPathPen
from fontTools.pens.transformPen import TransformPen
from fontTools.pens.boundsPen import BoundsPen

import os
H = os.path.join(os.path.dirname(__file__), "..", "..", "docs", "assets")
out = sys.argv[1]
fonts = {w: TTFont(f"{H}/fonts/manrope-latin-{w}-normal.woff2") for w in (500, 700)}

def text(s, size, weight=700, x=0, y=0, anchor="start", track=0.0):
    """Outline `s` at baseline y; returns (path d, width)."""
    f = fonts[weight]; gs = f.getGlyphSet(); cmap = f.getBestCmap(); upm = f["head"].unitsPerEm
    k = size / upm
    widths = [gs[cmap[ord(c)]].width * k + track for c in s]
    total = sum(widths) - track
    cx = {"start": x, "middle": x - total / 2, "end": x - total}[anchor]
    pen = SVGPathPen(gs, lambda v: f"{v:.2f}".rstrip("0").rstrip("."))
    for c, w in zip(s, widths):
        gs[cmap[ord(c)]].draw(TransformPen(pen, (k, 0, 0, -k, cx, y)))
        cx += w
    return pen.getCommands(), total

svg = open(sys.argv[2]).read()  # an SVG carrying the TestZeus wordmark group, e.g. the previous burrowdb-light.svg
tz = re.search(r'<g transform="translate\([0-9.]+ [0-9.]+\) scale\(0\.5\)">(.*?)</g></svg>', svg).group(1)

def tile(dark):
    # A periodic-table tile: atomic number 17 (PostgreSQL 17), "mass" 5432 (its port), symbol bDB, name burrowDB.
    ink = "#FFFFFF"
    num, _ = text("17", 13, 700, 12, 22)
    mass, _ = text("5432", 11, 500, 104, 21, "end")
    sym, _ = text("bDB", 44, 700, 58, 75, "middle", -1.5)
    name, _ = text("burrowDB", 11.5, 600 if 600 in fonts else 500, 58, 99, "middle")
    edge = "#93C5FD" if dark else "#1D4ED8"
    return (f'<defs><linearGradient id="bt" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#0FA2FF"/>'
            f'<stop offset="1" stop-color="#2563EB"/></linearGradient></defs>'
            f'<rect x="2" y="2" width="112" height="112" rx="6" fill="url(#bt)" stroke="{edge}" stroke-width="2"/>'
            f'<rect x="10" y="83" width="96" height="1.2" fill="{ink}" opacity=".45"/>'
            f'<path fill="{ink}" opacity=".9" d="{num}"/><path fill="{ink}" opacity=".75" d="{mass}"/>'
            f'<path fill="{ink}" d="{sym}"/><path fill="{ink}" opacity=".9" d="{name}"/>')

def full(dark):
    fg = "#f1f5f9" if dark else "#0f172a"; sub = "#94a3b8" if dark else "#64748b"
    word, ww = text("burrowDB", 46, 700, 132, 74, track=-0.5)
    by, bw = text("by", 15, 500, 136 + ww + 10, 74)
    tzx = 136 + ww + 10 + bw + 7
    mark = tz.replace('fill="#0f172a"', f'fill="{fg}"')
    w = tzx + 141 + 4
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w:.0f} 116" width="{w:.0f}" height="116" role="img" '
            f'aria-label="burrowDB by TestZeus"><title>burrowDB by TestZeus</title>'
            f'<!-- The bDB element tile and wordmark in Manrope (OFL), as outlines so they render without the font. -->'
            f'{tile(dark)}<path fill="{fg}" d="{word}"/><path fill="{sub}" d="{by}"/>'
            f'<!-- The TestZeus wordmark: TestZeus brand artwork. --><g transform="translate({tzx:.1f} 54.5) scale(0.5)">{mark}</g></svg>')

def icon():
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 116 116" width="116" height="116" role="img" '
            f'aria-label="burrowDB"><title>burrowDB</title>{tile(False)}</svg>')

open(f"{out}/burrowdb-light.svg", "w").write(full(False))
open(f"{out}/burrowdb-dark.svg", "w").write(full(True))
open(f"{out}/burrowdb-icon.svg", "w").write(icon())
print("ok")
