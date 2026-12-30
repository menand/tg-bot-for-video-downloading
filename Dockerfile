FROM golang:1.27.5-alpine3.25 AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ENV CGO_ENABLED=0
RUN go vet -tags integration ./... && \
    go test -c -tags integration -o /bot.test . && \
    go build -o /telegram-bot .

FROM alpine:3.25.1

# deno — JS-runtime для решения JS-челленджей YouTube (yt-dlp EJS, см. wiki/EJS)
RUN apk add --no-cache ca-certificates ffmpeg python3 py3-pip deno nftables su-exec

# yt-dlp через pip, а не PyInstaller-бинарём с GitHub: тот распаковывает себя
# при каждом запуске (десятки секунд на слабом VPS), pip-версия стартует ~1с.
# Формат версии у pip — 2026.12.12 (без ведущих нулей в месяце и дне).
# [default] обязателен: тянет yt-dlp-ejs (challenge solver скрипты) — без него
# YouTube отдаёт "Signature solving failed" даже при наличии deno.
ARG YT_DLP_VERSION=2026.12.12
RUN pip install --no-cache-dir --break-system-packages "yt-dlp[default]==${YT_DLP_VERSION}" && \
    yt-dlp --version

RUN adduser -D -g '' botuser && \
    mkdir -p /data && \
    chown botuser /data

COPY --from=builder /telegram-bot /telegram-bot
COPY --chmod=755 docker-entrypoint.sh /usr/local/bin/
ARG DEPLOY_COMMIT
LABEL org.opencontainers.image.revision=$DEPLOY_COMMIT
# Проверяем загрузчик в окружении бота без внешней сети и без тестового бинарника в образе.
RUN --network=none --mount=type=bind,from=builder,source=/bot.test,target=/bot.test \
    /bot.test -test.timeout=3m
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
