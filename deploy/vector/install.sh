#!/usr/bin/env bash
# Install an isolated collector for a trusted, operator-selected log path on Linux.
set -euo pipefail
umask 077
cd -- "$(dirname -- "$0")"
fail() { printf '%s\n' "$*" >&2; exit 1; }

: "${CAIRN_SERVICE:?Set CAIRN_SERVICE}"
: "${CAIRN_URL:?Set CAIRN_URL}"
: "${CAIRN_LOG_PATH:?Set CAIRN_LOG_PATH}"
if [[ -n ${CAIRN_WRITE_TOKEN_FILE:-} ]]; then
  [[ -z ${CAIRN_WRITE_TOKEN:-} ]] || fail 'Provide one of CAIRN_WRITE_TOKEN and CAIRN_WRITE_TOKEN_FILE'
  CAIRN_WRITE_TOKEN="$(cat -- "$CAIRN_WRITE_TOKEN_FILE")"
fi
: "${CAIRN_WRITE_TOKEN:?Set a source write token}"
export -n CAIRN_WRITE_TOKEN
export CAIRN_SERVICE
[[ $CAIRN_SERVICE =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,99}$ ]] || fail 'Invalid service name'
[[ $CAIRN_WRITE_TOKEN =~ ^[a-zA-Z0-9._~-]+$ && ${#CAIRN_WRITE_TOKEN} -ge 12 && ${#CAIRN_WRITE_TOKEN} -le 512 ]] || fail 'Use a scoped Cairn token'
url=${CAIRN_URL%/}
[[ $url =~ ^https?://([[:alnum:]._-]+|\[[[:xdigit:]:]+\])(:[0-9]+)?$ ]] || fail 'Set CAIRN_URL to an HTTP(S) origin'
if [[ $url == http://* && ! $url =~ ^http://(localhost|127\.0\.0\.1|\[::1\])(:[0-9]+)?$ ]]; then
  fail 'Use HTTPS when sending to a remote server'
fi
[[ $CAIRN_LOG_PATH =~ ^/[a-zA-Z0-9_./*?-]+$ && $CAIRN_LOG_PATH != *..* ]] || fail 'Provide an absolute log path or glob'

case "${CAIRN_VECTOR_BUFFER:-memory}" in
  memory) buffer='' ;;
  disk) buffer='s/type: memory/type: disk/; s/max_events: 256/max_size: 536870912/' ;;
  *) fail 'Set CAIRN_VECTOR_BUFFER to memory or disk' ;;
esac
render_configs() {
  local dir=$1
  sed -e "s|http://127.0.0.1:4318|$url|; s|/run/secrets|/etc/cairn-vector/secrets|" -e "$buffer" http.yaml > "$dir/http.yaml"
  sed "s|/var/log/myapp/\\*.log|$CAIRN_LOG_PATH|" file.yaml > "$dir/file.yaml"
  printf 'CAIRN_SERVICE=%s\n' "$CAIRN_SERVICE" > "$dir/service.env"
}
if [[ ${1:-} == --render ]]; then
  [[ $# == 2 && ! -e $2 ]] || fail 'Specify a new output directory for --render'
  mkdir -m 700 -- "$2"
  render_configs "$2"
  exit 0
fi
[[ $# == 0 && $(uname -s) == Linux && $EUID -eq 0 ]] || fail 'Run on Linux with systemd as root, or use --render OUTPUT'
for tool in curl tar sha256sum getent install useradd systemctl; do
  command -v "$tool" >/dev/null || fail "Missing $tool"
done
case "$(uname -m)" in
  aarch64|arm64) arch=aarch64; checksum=aec0855c07d594639ffb658640e4ae0efe2fec3dbb9a402c495887f4eab0bd76 ;;
  x86_64|amd64)  arch=x86_64; checksum=f69d412daca83eb4bd7bf561c92202b2ddf29123a8766412866a3d3a9a11f2cf ;;
  *) fail 'This installer supports Linux ARM64 and AMD64' ;;
esac
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
printf 'Authorization: Bearer %s\n' "$CAIRN_WRITE_TOKEN" > "$work/auth"
curl -fsS --max-time 15 -H "@$work/auth" -o /dev/null "$url/v1/ping"
version=0.63.0
asset="vector-$version-$arch-unknown-linux-musl.tar.gz"
curl -fsSL --proto '=https' --retry 3 "https://github.com/vectordotdev/vector/releases/download/v$version/$asset" -o "$work/vector.tar.gz"
printf '%s  %s\n' "$checksum" "$work/vector.tar.gz" | sha256sum --check --status || fail 'Vector checksum mismatch'
tar -xzf "$work/vector.tar.gz" -C "$work" --no-same-owner --wildcards '*/bin/vector'
binary=$(find "$work" -type f -path '*/bin/vector' -print -quit)
[[ -x $binary ]] || fail 'Vector binary missing'
render_configs "$work"
printf '%s' "$CAIRN_WRITE_TOKEN" > "$work/cairn_token"
unset CAIRN_WRITE_TOKEN
if ! getent passwd cairn-vector >/dev/null; then
  useradd --system --user-group --no-create-home --home-dir /var/lib/cairn-vector --shell /usr/sbin/nologin cairn-vector
fi
install -d -m 0755 /usr/local/libexec
install -d -m 0750 -o root -g cairn-vector /etc/cairn-vector /etc/cairn-vector/secrets
install -m 0640 -o root -g cairn-vector "$work/cairn_token" /etc/cairn-vector/secrets/cairn_token
"$binary" validate --no-environment "$work/file.yaml" "$work/http.yaml"
install -m 0755 "$binary" /usr/local/libexec/cairn-vector
install -m 0640 -o root -g cairn-vector "$work"/{file.yaml,http.yaml,service.env} /etc/cairn-vector/
install -m 0644 cairn-vector.service /etc/systemd/system/cairn-vector.service
systemctl daemon-reload
systemctl enable cairn-vector.service
systemctl restart cairn-vector.service
systemctl is-active --quiet cairn-vector.service
printf '%s\n' "Grant cairn-vector read access to $CAIRN_LOG_PATH and verify the first event in the console."
