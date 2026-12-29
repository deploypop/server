#!/bin/bash
# First installation only. Never starts, stops or upgrades an application service.
set -euo pipefail
umask 077
unset DOCKER_CONTEXT DOCKER_CONFIG
export DOCKER_HOST=unix:///var/run/docker.sock HOME=/root
export PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin
[[ $(id -u) = 0 && ( $# = 3 || $# = 4 ) && $2 = /* && $3 = /* ]] || exit 2
if [[ $# = 4 ]]; then
  [[ $1 = build && $4 = /* ]] || exit 2
fi
case "$1" in
  manage) file=release_cli.py; entry=deploypop-release ;;
  build) file=build_host.py; entry=deploypop-builder ;;
  *) exit 2 ;;
esac
[[ -f $3 && ! -L $3 && $(stat -c %u "$3") = 0 ]] || exit 1
cd "$2"
# The kit digest and public key must first be approved out of band.
test -z "$(find . \( ! -user root -o -perm /022 -o -type l \) -print -quit)"
sha256sum --strict --check --quiet SHA256SUMS
openssl pkey -pubin -in "$3" -text -noout | grep -q 'ED25519'
base=/usr/local/lib/deploypop-release
home=/var/lib/deploypop-release
command=/usr/local/sbin/$entry
for path in "$base" "$home" "$command"; do
  [[ ! -e $path && ! -L $path ]] || exit 1
done
test -d /opt/deploypop-live/bin
if [[ "$1" = build ]]; then
  [[ "$(uname -m)" = "$(cat architecture)" ]] || exit 1
  test -x /opt/deploypop-live/bin/build-agent
  test -d go-proxy
  while read -r ref; do docker image inspect "$ref" >/dev/null; done <images.txt
  docker info --format '{{json .Runtimes}}' | grep -q '"runsc"'
  # The optional fourth argument is a private file path, never a credential.
  /usr/bin/python3 -IB - "$PWD/modules" "$home" "${4:-}" <<'PY'
import sys
from pathlib import Path
sys.path.insert(0, sys.argv[1])
from build_host import install_registry
try:
    install_registry(Path(sys.argv[2]), Path(sys.argv[3]) if sys.argv[3] else None)
except (OSError, ValueError, TypeError, KeyError, RuntimeError):
    sys.exit("Cannot provision private registry configuration")
PY
else
  test -f /etc/deploypop/live/release.json
  test -f /etc/deploypop/live/build.ssh
fi
install -d -m 700 "$home" "$base"
install -m 600 "$3" "$home/platform.pub"
install -m 600 modules/*.py "$base/"
if [[ "$1" = build ]]; then
  install -d -m 700 "$home/work"
  cp -R go-proxy "$home/work/"
  install -m 700 bootstrap "$home/bootstrap"
else
  install -d -m 700 "$home"/{backups,bundles,reviews,sources}
fi
install -m 755 "$base/$file" "$command"
