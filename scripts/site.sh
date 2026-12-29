#!/bin/sh
# Puts the page about limctl together in dist/site.
set -eu
cd "$(dirname "$0")/.."
web=supervisor/internal/api/web out=dist/site
rm -rf "$out"; mkdir -p "$out/fonts" "$out/images"
cp site/*.html site/*.css site/*.js "$web/icon.svg" "$out/"; cp "$web"/fonts/* "$out/fonts/"; cp site/images/* "$out/images/"
cp site/install.sh "$out/"
# The program itself, answered by made-up data in place of a server.
mkdir "$out/demo"; cp -r "$web"/* site/demo/shim.js "$web"/../webtest/mock/data.mjs "$web"/../webtest/mock/base.json "$out/demo/"
sed 's#src="app.js"#src="shim.js"#; s#<meta charset="utf-8">#&<meta name="robots" content="noindex">#' "$web/index.html" >"$out/demo/index.html"
touch "$out/.nojekyll"
echo "$out"
