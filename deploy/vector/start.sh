#!/bin/sh
set -eu
# Only render an operator-defined origin. Event fields never select a destination.
if ! printf '%s' "$CAIRN_URL" | grep -Eq '^https?://([A-Za-z0-9._-]+|\[[0-9a-fA-F:]+\])(:[0-9]+)?/?$' || [ "$(printf '%s' "$CAIRN_URL" | wc -l)" -ne 0 ]; then
  echo 'Set CAIRN_URL to an HTTP(S) origin' >&2
  exit 1
fi
if ! printf '%s' "$CAIRN_URL" | grep -Eq '^https://|^http://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?/?$' && [ "${CAIRN_ALLOW_HTTP:-false}" != "true" ]; then
  echo 'Use HTTPS for remote collectors or explicitly allow plaintext in an isolated test network' >&2
  exit 1
fi
umask 077
case "${CAIRN_VECTOR_BUFFER:-memory}" in
  memory) buffer='' ;;
  disk) buffer='s/type: memory/type: disk/; s/max_events: 256/max_size: 536870912/' ;;
  *) echo 'Set CAIRN_VECTOR_BUFFER to memory or disk' >&2; exit 1 ;;
esac
sed -e "s|http://127.0.0.1:4318|${CAIRN_URL%/}|" -e "$buffer" /etc/vector/http.yaml > /tmp/http.yaml
if [ "${1:-}" = "--validate" ]; then
  exec vector validate --no-environment /etc/vector/docker.yaml /tmp/http.yaml
fi
exec vector --config /etc/vector/docker.yaml --config /tmp/http.yaml
