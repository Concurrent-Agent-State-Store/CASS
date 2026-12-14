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
/* Earthy palette, one system used everywhere.
   ink   #2F2A24  body text        bark  #4A4038  panels, table heads
   terra #A85A3C  primary accent   clay  #C98B5E  secondary accent
   olive #6E7256  third accent     sand  #EFE7DA  fills
   cream #FBF7F1  page             mute  #857A6C  secondary text        */
@page { size: 13.333in 7.5in; margin: 0; }
html,body{margin:0;padding:0}
body{font-family:Helvetica,Arial,sans-serif;color:#2F2A24;font-size:17pt;
  line-height:1.38;background:#FBF7F1}

/* title slide */
#title-block-header{height:7.5in;box-sizing:border-box;padding:1.9in 1in 0;
  background:#4A4038;color:#FBF7F1;break-after:page}
#title-block-header .title{font-size:40pt;line-height:1.15;margin:0 0 18pt;font-weight:700}
#title-block-header .subtitle{font-size:20pt;font-weight:400;color:#C98B5E;margin:0 0 42pt}
#title-block-header .author{font-size:15pt;color:#D9CEBF;margin:0}

/* one slide per level-2 section */
section.level2{height:7.5in;box-sizing:border-box;padding:0.6in 0.8in;
  break-before:page;overflow:hidden;background:#FBF7F1}
section.level2 > h2{font-size:26pt;font-weight:700;margin:0 0 10pt;color:#4A4038;
  border-bottom:2.5pt solid #A85A3C;padding-bottom:5pt}

/* section divider slides */
section.level2.divider{background:#4A4038;color:#FBF7F1;padding:2.6in 1in 0}
section.level2.divider > h2{font-size:40pt;color:#FBF7F1;border:0;margin:0 0 10pt;padding:0}
section.level2.divider p{font-size:19pt;color:#C98B5E;margin:0;max-width:9in}

p{margin:0 0 9pt}
ul{margin:0 0 9pt;padding-left:22pt}
li{margin:0 0 7pt}
strong{color:#A85A3C}
em{color:#6E7256;font-style:italic}
code{font-family:"SF Mono",Menlo,monospace;font-size:14pt;background:#EFE7DA;
  padding:1px 5px;border-radius:3px;color:#4A4038}

table{border-collapse:collapse;font-size:15pt;margin:6pt 0 10pt;width:100%}
th{background:#4A4038;color:#FBF7F1;text-align:left;padding:5px 10px;font-size:14pt;
  font-weight:600}
td{border-bottom:1px solid #DDD2C2;padding:5px 10px}
tr:nth-child(even) td{background:#F5EFE6}
tr td:first-child{font-weight:600;color:#4A4038}

img{max-width:100%;max-height:4.5in;display:block;margin:6pt auto}
blockquote{margin:12pt 0;padding:10pt 18pt;border-left:5px solid #A85A3C;
  background:#F5EFE6;font-size:18pt;color:#4A4038}
blockquote p{margin:0}
.big{font-size:32pt;font-weight:700;color:#A85A3C;line-height:1.22;margin:16pt 0}
.note{font-size:14pt;color:#857A6C;margin-top:10pt}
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
