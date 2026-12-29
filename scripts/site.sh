#!/bin/sh
# Puts the page about agctl together in dist/site. The cards at its top come from the sign-in page of the program.
set -eu
cd "$(dirname "$0")/.."
web=supervisor/internal/api/web out=dist/site
rm -rf "$out"; mkdir -p "$out/fonts" "$out/images"
cp site/index.html site/404.html site/site.js "$out/"; cp "$web/room.js" "$web/dom.js" "$web/ui.js" "$web/icon.svg" "$out/"; cp "$web"/fonts/* "$out/fonts/"; cp site/images/* "$out/images/"
{ cat site/site.css; echo; grep -E '^\.(room|card|meters|request|pill|dots) ' "$web/style.css"; grep -E '^\.card( |-)' "$web/style.css" | grep -v '^\.card ' ; echo '.gate i, .hero code i { font-style: normal; color: var(--hot); } .hero .pill i { color: var(--dim); } @media (max-width: 900px) { .room { position: relative; inset: auto; height: 42svh; min-height: 300px; margin-inline: -24px; mask: linear-gradient(transparent, black 12%, black 74%, transparent); } .world { left: 50%; top: 50%; } }'; } >"$out/site.css"
touch "$out/.nojekyll"
echo "$out"
