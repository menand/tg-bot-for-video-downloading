#!/bin/sh
set -eu

# В контейнере этот файл подменяет только бинарник бота, стартовый скрипт остаётся штатным.
if [ "$0" = /telegram-bot ]; then
    exec python3 - "${1:-filtered}" <<'PY'
import os
import socket
import sys

assert os.getuid() == 1000
with open("/proc/self/status") as status:
    assert any(line.startswith("CapEff:") and int(line.split()[1], 16) == 0 for line in status)
address = socket.gethostbyname("peer")
try:
    with socket.create_connection((address, 8080), timeout=3):
        assert sys.argv[1] == "control", "доступ к соседнему контейнеру не заблокирован"
except ConnectionRefusedError:
    assert sys.argv[1] == "filtered", "соседний контейнер недоступен ещё до установки правил"
print("DNS и проверка соединения прошли успешно:", sys.argv[1])
PY
fi

compose() {
    docker compose --env-file /dev/null -p "bot-network-test-$$" -f docker-compose.yml -f - "$@" <<'YAML'
services:
  bot:
    env_file: !reset []
    volumes: !override
      - ./test-docker-network.sh:/telegram-bot:ro
    restart: "no"
  peer:
    image: ${COMPOSE_PROJECT_NAME}-bot
    pull_policy: never
    entrypoint: ["python3", "-m", "http.server", "8080", "--directory", "/tmp"]
    healthcheck:
      test: ["CMD", "python3", "-c", "import socket; socket.create_connection(('127.0.0.1', 8080))"]
      interval: 1s
networks:
  default:
    internal: true
YAML
}

trap 'compose down --rmi local' EXIT
compose build bot
compose up -d --wait --wait-timeout 15 peer
compose run --rm --no-deps --entrypoint /sbin/su-exec bot botuser /telegram-bot control
compose run --rm --no-deps bot
