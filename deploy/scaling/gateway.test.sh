#!/usr/bin/env bash
set -euo pipefail

# Keep this test on loopback in one isolated container. A closed port models
# a starting peer. A second peer closes the connection after receiving a POST.
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
docker run --rm -i --network none --pull never \
  --mount "type=bind,source=$root/docker/gateway/nginx.conf,target=/base.conf,readonly" \
  --entrypoint sh fraud-postgres-gateway:local -eu -s <<'SH'
cat >/tmp/peers.conf <<'NGINX'
upstream starting {
  server 127.0.0.1:19001 max_fails=0;
  server 127.0.0.1:19002 backup;
}
upstream closed {
  server 127.0.0.1:19004 max_fails=0;
  server 127.0.0.1:19002 backup;
}
server {
  listen 127.0.0.1:19002;
  location / {
    proxy_set_header X-Fixture $request_body;
    proxy_pass http://127.0.0.1:19003;
  }
}
server {
  listen 127.0.0.1:19003;
  return 200 "$request_method|$http_x_fixture";
}
server {
  listen 127.0.0.1:19004;
  return 444;
}
NGINX
sed -e '/^http {/a\    include /tmp/peers.conf;' \
  -e 's/decisions decision-engine-service:8082;/decisions starting;/' \
  -e 's/cases case-manager-service:8086;/cases closed;/' /base.conf >/tmp/test.conf
nginx -c /tmp/test.conf
url=http://127.0.0.1:8080/services
for i in 1 2 3 4 5; do
  if wget -qO- http://127.0.0.1:8080/healthz >/dev/null; then break; fi
  sleep 1
done
[ "$(wget -qO- "$url/decisions/echo")" = 'GET|' ]
[ "$(wget -qO- --post-data='test=1' "$url/decisions/echo")" = 'POST|test=1' ]
if wget -O- "$url/decisions/internal/scaling-metrics" 2>/tmp/private; then exit 1; fi
grep -q '404' /tmp/private
if wget -O- --post-data='test=2' "$url/cases/echo" 2>/tmp/closed; then exit 1; fi
grep -q '502' /tmp/closed
echo 'Gateway preserved requests and did not replay a sent POST.'
SH
