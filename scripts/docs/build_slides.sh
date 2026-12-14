#!/usr/bin/env bash
# Render a markdown deck to a landscape PDF, one slide per `##` heading.
#
# Same route as build_pdf.sh (pandoc -> styled HTML -> headless Chrome
# print-to-pdf), because there is no LaTeX on this machine. The difference is
# the page box: 13.333in x 7.5in is 16:9, so the PDF opens as slides rather
# than as a document, and each section is forced onto its own page.
#
# Usage: scripts/docs/build_slides.sh docs/slides.md [out.pdf]
set -euo pipefail

SRC=${1:?usage: build_slides.sh <markdown> [out.pdf]}
OUT=${2:-${SRC%.md}.pdf}
CHROME="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

[[ -x "$CHROME" ]] || { echo "Chrome not found at $CHROME" >&2; exit 1; }
command -v pandoc >/dev/null || { echo "pandoc not installed" >&2; exit 1; }

cat > "$TMP/slides.css" <<'CSS'
@page { size: 13.333in 7.5in; margin: 0; }
html,body{margin:0;padding:0}
body{font-family:Helvetica,Arial,sans-serif;color:#15202b;font-size:17pt;line-height:1.35}

/* title slide */
#title-block-header{height:7.5in;box-sizing:border-box;padding:1.9in 1in 0;
  background:#15202b;color:#fff;break-after:page}
#title-block-header .title{font-size:40pt;line-height:1.15;margin:0 0 18pt;font-weight:700}
#title-block-header .subtitle{font-size:20pt;font-weight:400;color:#9fb3c8;margin:0 0 42pt}
#title-block-header .author{font-size:15pt;color:#cfd9e3;margin:0}

/* one slide per level-2 section */
section.level2{height:7.5in;box-sizing:border-box;padding:0.62in 0.8in;
  break-before:page;overflow:hidden}
section.level2 > h2{font-size:27pt;font-weight:700;margin:0 0 4pt;color:#15202b}
section.level2 > h2 + p.lede{font-size:15pt;color:#5b6b7c;margin:0 0 16pt;font-style:italic}
p{margin:0 0 9pt}
ul{margin:0 0 9pt;padding-left:22pt}
li{margin:0 0 7pt}
strong{color:#0b4f6c}
code{font-family:"SF Mono",Menlo,monospace;font-size:14pt;background:#eef2f5;padding:1px 4px;border-radius:3px}

table{border-collapse:collapse;font-size:15pt;margin:4pt 0 10pt;width:100%}
th{background:#15202b;color:#fff;text-align:left;padding:4px 9px;font-size:14pt}
td{border-bottom:1px solid #d4dce4;padding:4px 9px}
tr td:first-child{font-weight:600}

img{max-width:100%;max-height:4.6in;display:block;margin:6pt auto}
blockquote{margin:10pt 0;padding:8pt 16pt;border-left:4px solid #0b4f6c;
  background:#f3f7fa;font-size:18pt}
blockquote p{margin:0}
.big{font-size:34pt;font-weight:700;color:#0b4f6c;line-height:1.2;margin:14pt 0}
CSS

SRC_ABS=$(cd "$(dirname "$SRC")" && pwd)/$(basename "$SRC")
SRC_DIR=$(cd "$(dirname "$SRC")" && pwd)
REPO_ROOT=$(cd "$SRC_DIR/.." && pwd)
( cd "$TMP" && pandoc "$SRC_ABS" -f markdown-implicit_figures -s -c slides.css --embed-resources --section-divs \
    --resource-path=".:$SRC_DIR:$REPO_ROOT" -o deck.html )

"$CHROME" --headless --disable-gpu --no-pdf-header-footer \
  --print-to-pdf="$OUT" "file://$TMP/deck.html" 2>/dev/null

PAGES=$(python3 -c "
import re
d=open('$OUT','rb').read()
print(len(re.findall(rb'/Type\s*/Page[^s]',d)))")
echo "$OUT: $PAGES slides ($(( $(stat -f%z "$OUT") / 1024 ))KB)"
