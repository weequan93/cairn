#!/bin/sh
# Run Cairn for development. The console is read from this checkout, so changes to
# console/ and site/assets show up on refresh. Changes to Go code need a restart.
set -eu
repo=$(cd "$(dirname "$0")/.." && pwd)
port=${CAIRN_PORT:-4318}
if command -v go >/dev/null 2>&1; then
  cd "$repo"
  CAIRN_CONSOLE_DEV="$repo" exec go run . -port "$port" -data "$repo/data-dev"
fi
# No Go on this machine: build inside the Go image. Modules and build results are
# cached, and data is kept in the cairn-dev-data volume.
echo "Console: http://127.0.0.1:$port/console/  (user: admin)"
echo "Password: docker exec cairn-dev cat /data/admin.password"
tty=; [ -t 0 ] && tty=-t
exec docker run --rm --init -i $tty --name cairn-dev -p "127.0.0.1:$port:$port" \
  -v "$repo":/src:ro -v cairn-dev-data:/data -v "${CAIRN_GO_CACHE:-cairn-go-cache}":/cache \
  -e GOPATH=/cache/go -e GOCACHE=/cache/go-build \
  -e CAIRN_LISTEN=0.0.0.0 -e CAIRN_CONSOLE_DEV=/src -e CAIRN_ADMIN_PASSWORD_FILE=/data/admin.password \
  -w /src golang:1.27.5-trixie sh -c "
    # The server is reachable from outside the container, so it needs an explicit password.
    [ -s /data/admin.password ] || (umask 077; head -c 24 /dev/urandom | base64 > /data/admin.password)
    go build -o /tmp/cairn . && exec /tmp/cairn -port $port -data /data -allow-http"
