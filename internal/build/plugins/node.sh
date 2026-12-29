set -eu
mkdir app
cp -R /input/. app/
cd app
npm ci --offline --no-audit --no-fund >/dev/null 2>&1
npm run build --if-present >/dev/null 2>&1
 npm prune --offline --omit=dev --ignore-scripts --no-audit --no-fund >/dev/null 2>&1
 # Only npm command links are translated inside the untrusted sandbox.
 # The supervisor still rejects every symlink in the output archive.
 node <<'BINLINKS'
const fs = require("node:fs"), path = require("node:path");
const modules = path.resolve("node_modules");
function visit(dir) {
 for (const e of fs.readdirSync(dir, {withFileTypes:true})) {
  const file = path.join(dir, e.name);
  if (e.isDirectory()) { visit(file); continue; }
  if (!e.isSymbolicLink() || path.basename(dir) !== ".bin") continue;
  const dest = fs.readlinkSync(file);
  if (!/^\.\.\/(?:@[a-zA-Z0-9_.-]+\/)?[a-zA-Z0-9_-][a-zA-Z0-9_.-]*(?:\/[a-zA-Z0-9_-][a-zA-Z0-9_.-]*)+$/.test(dest)) continue;
  const target = path.resolve(dir, dest);
  if (!target.startsWith(modules + "/") || fs.realpathSync(target) !== target || !fs.statSync(target).isFile()) continue;
  fs.unlinkSync(file);
  fs.writeFileSync(file, '#!/bin/sh\nexec "$(dirname "$0")/' + dest + '" "$@"\n', {flag:"wx",mode:0o755});
 }
}
if (fs.existsSync(modules) && fs.lstatSync(modules).isDirectory()) visit(modules);
BINLINKS
 rm -f package-lock.json
tar cf - .
