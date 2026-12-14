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
/* Navy / white / gold, the conventional scheme for a serious technical talk.
   Every pairing below was checked for WCAG AA contrast.
     navy  #1B2A4A  panels, table heads, strong text   14.2:1 on white
     slate #2F3E56  secondary dark
     gold  #C9A84C  accent, DARK BACKGROUNDS ONLY       6.2:1 on navy
                    (gold on white is 2.3:1 and is never used for text)
     ink   #16202E  body text                          16.4:1 on white
     muted #5A6B7F  secondary text                      5.5:1 on white  */
@page { size: 13.333in 7.5in; margin: 0; }
html,body{margin:0;padding:0}
body{font-family:Helvetica,Arial,sans-serif;color:#16202E;font-size:17pt;
  line-height:1.4;background:#FFFFFF}

/* title slide */
#title-block-header{height:7.5in;box-sizing:border-box;padding:1.75in 1in 0;
  background:#1B2A4A;color:#FFFFFF;break-after:page;
  border-bottom:10pt solid #C9A84C}
#title-block-header .title{font-size:40pt;line-height:1.14;margin:0 0 16pt;font-weight:700}
#title-block-header .subtitle{font-size:20pt;font-weight:400;color:#C9A84C;margin:0 0 44pt}
#title-block-header .author{font-size:15pt;color:#C8D3E0;margin:0}

/* content slides */
section.level2{height:7.5in;box-sizing:border-box;padding:0.6in 0.8in;
  break-before:page;overflow:hidden;background:#FFFFFF}
section.level2 > h2{font-size:26pt;font-weight:700;margin:0 0 12pt;color:#1B2A4A;
  border-bottom:2pt solid #1B2A4A;padding-bottom:6pt}

/* section dividers */
section.level2.divider{background:#1B2A4A;color:#FFFFFF;padding:2.5in 1in 0;
  border-left:14pt solid #C9A84C}
section.level2.divider > h2{font-size:42pt;color:#FFFFFF;border:0;margin:0 0 12pt;padding:0}
section.level2.divider p{font-size:19pt;color:#C9A84C;margin:0;max-width:9in}

p{margin:0 0 10pt}
ul{margin:0 0 10pt;padding-left:22pt}
li{margin:0 0 7pt}
strong{color:#1B2A4A}
em{color:#5A6B7F;font-style:italic}
code{font-family:"SF Mono",Menlo,monospace;font-size:14pt;background:#F2F5F8;
  padding:1px 5px;border-radius:3px;color:#1B2A4A}

table{border-collapse:collapse;font-size:15pt;margin:6pt 0 10pt;width:100%}
th{background:#1B2A4A;color:#FFFFFF;text-align:left;padding:6px 10px;font-size:14pt;
  font-weight:600}
td{border-bottom:1px solid #D7DEE6;padding:6px 10px}
tr:nth-child(even) td{background:#F2F5F8}
tr td:first-child{font-weight:600;color:#1B2A4A}

img{max-width:100%;max-height:4.5in;display:block;margin:6pt auto}
blockquote{margin:12pt 0;padding:12pt 20pt;border-left:5px solid #C9A84C;
  background:#F2F5F8;font-size:18pt;color:#1B2A4A}
blockquote p{margin:0}
.big{font-size:31pt;font-weight:700;color:#1B2A4A;line-height:1.24;margin:14pt 0}
.note{font-size:14pt;color:#5A6B7F;margin-top:10pt}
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
