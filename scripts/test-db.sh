#!/usr/bin/env bash
# PostgreSQL in a container for the services' tests (`just services-test`, CI): start prints its id, url its address.
# The image is the chart's, from Docker Hub. The port is whatever is free, so that jobs sharing a Docker daemon don't clash.
set -euo pipefail
cd "$(dirname "$0")/.."
case "${1:-}" in
    start)
        pin=$(grep -A2 '^  postgres:$' charts/slipway/values.yaml | awk '/tag:/{t=$2} /digest:/{d=$2} END{print t "@" d}')
        id=$(docker run -d --rm -e POSTGRES_PASSWORD=test -p 127.0.0.1::5432 "docker.io/library/postgres:$pin")
        for _ in $(seq 60); do
            # Over TCP: the first server, which only runs the setup, doesn't listen there.
            docker exec "$id" pg_isready -q -h 127.0.0.1 -U postgres && { echo "$id"; exit 0; }
            sleep 1
        done
        docker logs "$id" >&2; docker rm -f "$id" >/dev/null; exit 1
        ;;
    url) echo "postgres://postgres:test@$(docker port "$2" 5432/tcp | head -n1)/postgres?sslmode=disable" ;;
    stop) docker rm -f "$2" >/dev/null ;;
    *) echo "usage: test-db.sh start | url <id> | stop <id>" >&2; exit 2 ;;
esac
