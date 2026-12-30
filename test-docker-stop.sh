#!/bin/sh
set -eu

# Оставляем init и права из Compose, вместо бота запускаем обработчик SIGTERM.
compose() {
    docker compose --env-file /dev/null -p "bot-stop-test-$$" -f docker-compose.yml -f - "$@" <<'YAML'
services:
  bot:
    env_file: !reset []
    volumes: !reset []
    network_mode: none
    restart: "no"
    entrypoint: ["/sbin/su-exec", "botuser", "sh", "-c"]
    command:
      - |
        trap 'echo SIGTERM; exit 0' TERM
        touch /tmp/ready
        while true; do sleep 0.1; done
    healthcheck:
      test: ["CMD", "test", "-f", "/tmp/ready"]
      interval: 1s
YAML
}

trap 'compose down --rmi local' EXIT
compose up --build --wait --wait-timeout 15
compose stop -t 5 bot
compose logs --no-log-prefix bot | grep -Fx SIGTERM
