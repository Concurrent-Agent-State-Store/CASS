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
/* Navy / white / gold. Contrast checked: ink-on-white 16.4, navy-on-white
   14.2, white-on-navy 14.2, gold-on-navy 6.2, muted-on-white 5.5.
   Gold on white is 2.3 and is never used for text on a light slide. */
@page { size: 13.333in 7.5in; margin: 0; }
html,body{margin:0;padding:0}
body{font-family:Helvetica,Arial,sans-serif;color:#16202E;font-size:18pt;
  line-height:1.4;background:#FFFFFF;-webkit-font-smoothing:antialiased}

/* ---- title ---- */
#title-block-header{height:7.5in;box-sizing:border-box;padding:0 1in;
  background:#1B2A4A;color:#FFFFFF;break-after:page;
  display:flex;flex-direction:column;justify-content:center;
  border-bottom:12pt solid #C9A84C}
#title-block-header .title{font-size:44pt;line-height:1.1;margin:0 0 20pt;
  font-weight:700;letter-spacing:-0.5pt;max-width:10.5in}
#title-block-header .subtitle{font-size:21pt;font-weight:400;color:#C9A84C;margin:0 0 50pt}
#title-block-header .author{font-size:15pt;color:#A9B8CC;margin:0}

/* ---- content slides: compose vertically, never hug the top ---- */
section.level2{height:7.5in;box-sizing:border-box;padding:0.7in 0.85in;
  break-before:page;overflow:hidden;background:#FFFFFF;
  display:flex;flex-direction:column;justify-content:center}
section.level2 > h2{font-size:30pt;font-weight:700;margin:0 0 20pt;color:#1B2A4A;
  letter-spacing:-0.4pt;line-height:1.12;flex:none}
section.level2 > h2::after{content:"";display:block;width:64pt;height:4pt;
  background:#C9A84C;margin-top:12pt}

/* ---- dividers ---- */
section.level2.divider{background:#1B2A4A;color:#FFFFFF;padding:0 1in;
  border-left:16pt solid #C9A84C;justify-content:center}
section.level2.divider > h2{font-size:46pt;color:#FFFFFF;margin:0 0 14pt;letter-spacing:-1pt}
section.level2.divider > h2::after{display:none}
section.level2.divider p{font-size:20pt;color:#C9A84C;margin:0;max-width:9in}

p{margin:0 0 12pt}
ul{margin:0 0 12pt;padding-left:24pt}
li{margin:0 0 10pt}
strong{color:#1B2A4A;font-weight:700}
em{color:#5A6B7F;font-style:italic}
code{font-family:"SF Mono",Menlo,monospace;font-size:15pt;background:#F2F5F8;
  padding:1px 6px;border-radius:3px;color:#1B2A4A}

/* ---- stat row: the number is the message ---- */
.stats{display:flex;gap:18pt;margin:6pt 0 16pt}
.stat{flex:1;background:#F2F5F8;border-top:5pt solid #1B2A4A;padding:16pt 18pt 18pt}
.stat.accent{border-top-color:#B3432F}
.stat .n{font-size:40pt;font-weight:700;color:#1B2A4A;line-height:1;
  letter-spacing:-1pt;display:block;margin-bottom:8pt}
.stat.accent .n{color:#B3432F}
.stat .l{font-size:14.5pt;color:#44566E;line-height:1.3;display:block}

/* ---- two columns ---- */
.cols{display:flex;gap:28pt;align-items:stretch;margin:0 0 14pt}
.cols > *{flex:1;min-width:0}
.cols p:last-child,.cols ul:last-child{margin-bottom:0}

/* ---- card ---- */
.card{background:#F2F5F8;border-left:5pt solid #1B2A4A;padding:14pt 18pt;margin:0;
  display:flex;flex-direction:column}
.card.accent{border-left-color:#B3432F}
.card h4{margin:0 0 6pt;font-size:17pt;color:#1B2A4A}
.card p{margin:0;font-size:15.5pt;line-height:1.35}

/* ---- tables ---- */
table{border-collapse:collapse;font-size:16pt;margin:4pt 0 12pt;width:100%}
th{background:#1B2A4A;color:#FFFFFF;text-align:left;padding:7px 12px;font-size:14.5pt;
  font-weight:600;letter-spacing:0.2pt}
td{border-bottom:1px solid #D7DEE6;padding:7px 12px}
tr:nth-child(even) td{background:#F7F9FB}
tr td:first-child{font-weight:600;color:#1B2A4A}

img{max-width:100%;max-height:4.7in;display:block;margin:0 auto}
blockquote{margin:4pt 0 12pt;padding:16pt 24pt;border-left:6pt solid #C9A84C;
  background:#F2F5F8;font-size:19pt;color:#1B2A4A;line-height:1.38}
blockquote p{margin:0}
.big{font-size:34pt;font-weight:700;color:#1B2A4A;line-height:1.2;margin:0 0 18pt;
  letter-spacing:-0.6pt}
.note{font-size:14.5pt;color:#5A6B7F;margin:10pt 0 0}
.kicker{font-size:16pt;color:#5A6B7F;margin:0 0 14pt}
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
