#!/usr/bin/env bash
# Render a markdown deliverable to PDF and report its page count.
#
# The Experiments report is capped at 5 pages and the Lessons Learned
# reflection at 5, so page count is a submission requirement, not a
# preference. This script exists so the count can be checked rather than
# estimated: word counts do not predict it, because tables cost far more
# vertical space than prose.
#
# No LaTeX on this machine (pandoc's default engine is unavailable), so the
# route is pandoc -> styled HTML -> headless Chrome print-to-pdf. Chrome is
# used only as a renderer; nothing is uploaded.
#
# Usage: scripts/docs/build_pdf.sh docs/experiments.md [out.pdf]
set -euo pipefail

SRC=${1:?usage: build_pdf.sh <markdown> [out.pdf]}
OUT=${2:-${SRC%.md}.pdf}
CHROME="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

[[ -x "$CHROME" ]] || { echo "Chrome not found at $CHROME" >&2; exit 1; }
command -v pandoc >/dev/null || { echo "pandoc not installed" >&2; exit 1; }

cat > "$TMP/print.css" <<'CSS'
body{font-family:Helvetica,Arial,sans-serif;font-size:10.5pt;line-height:1.28;margin:0}
h1{font-size:15pt;margin:0 0 6pt}
h2{font-size:12.5pt;margin:9pt 0 3pt}
h3{font-size:11pt;margin:7pt 0 2pt}
h2.exp{background:#0b4f6c;color:#fff;padding:3pt 7pt;font-size:13pt;margin:11pt 0 4pt}
p{margin:0 0 4pt;text-align:justify}
ul{margin:0 0 4pt;padding-left:15pt}
li{margin:0 0 1.5pt;text-align:justify}
table{border-collapse:collapse;font-size:9.5pt;margin:3pt 0 5pt}
th,td{border:1px solid #999;padding:1px 5px}
code{font-size:9.5pt}
CSS

# pandoc resolves -c against its working directory, not the output's, so the
# stylesheet must be found from inside $TMP or --embed-resources silently
# skips it and the document renders with default styling.
SRC_ABS=$(cd "$(dirname "$SRC")" && pwd)/$(basename "$SRC")
# --resource-path is needed for the same reason as the cd above: pandoc
# resolves BOTH the stylesheet and any image path against its working
# directory, so figures referenced relative to the source silently fail to
# embed (a warning only) and the PDF renders without them.
SRC_DIR=$(cd "$(dirname "$SRC")" && pwd)
REPO_ROOT=$(cd "$SRC_DIR/.." && pwd)
( cd "$TMP" && pandoc "$SRC_ABS" -f markdown-implicit_figures -s -c print.css --embed-resources \
    --resource-path=".:$SRC_DIR:$REPO_ROOT" -o doc.html )
"$CHROME" --headless --disable-gpu --no-pdf-header-footer \
  --print-to-pdf="$OUT" "file://$TMP/doc.html" 2>/dev/null

PAGES=$(python3 -c "
import re,sys
d=open('$OUT','rb').read()
print(len(re.findall(rb'/Type\s*/Page[^s]',d)))")
echo "$OUT: $PAGES pages ($(( $(stat -f%z "$OUT") / 1024 ))KB)"
