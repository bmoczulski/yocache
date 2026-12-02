#!/bin/bash
# Put an nginx reverse proxy with a small request-body limit in front of a
# yocache server, to measure how the batched setscene check adapts its chunk
# size (the proxy answers 413 Payload Too Large, without telling the limit).
#
# Usage: limited-proxy.sh start [max-body] | stop
#   Environment: UPSTREAM [127.0.0.1:16768]  PORT [16769]
#   max-body is an nginx size, default 256k (~1600 sstate paths of JSON).
set -euo pipefail
NAME=yocache-bench-proxy
UPSTREAM=${UPSTREAM:-127.0.0.1:16768}; PORT=${PORT:-16769}
case ${1:-} in
start)
	conf=$(mktemp -d)/nginx.conf
	cat > "$conf" <<NGINX
events {}
http {
    server {
        listen $PORT;
        client_max_body_size ${2:-256k};
        location / {
            proxy_pass http://$UPSTREAM;
            proxy_http_version 1.1;
            proxy_set_header Connection "";
        }
    }
}
NGINX
	podman run -d --rm --name "$NAME" --network=host -v "$conf":/etc/nginx/nginx.conf:ro,Z \
		docker.io/library/nginx:alpine >/dev/null
	for _ in $(seq 1 30); do curl -sf "http://localhost:$PORT/healthz" >/dev/null && break; sleep 0.5; done
	echo "proxy on http://localhost:$PORT -> $UPSTREAM, client_max_body_size ${2:-256k}"
	;;
stop) podman stop "$NAME" >/dev/null && echo stopped ;;
*) echo "usage: $0 start [max-body] | stop" >&2; exit 1 ;;
esac
