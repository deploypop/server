set -eu
mkdir app
cp -R /input/. app/
cd app
npm ci --offline --no-audit --no-fund >/dev/null 2>&1
npm run build --if-present >/dev/null 2>&1
test -f dist/index.html
cd dist
tar cf - .
