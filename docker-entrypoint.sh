#!/bin/sh
set -eu

grep -Eq '^nameserver[[:space:]]+127\.0\.0\.11([[:space:]]|$)' /etc/resolv.conf || {
    echo 'Для сетевой изоляции требуется отдельная сеть Docker Compose со встроенным DNS' >&2
    exit 1
}

# Проверяем адрес каждого соединения, включая редиректы и фрагменты yt-dlp/ffmpeg.
# DNS пропускаем до перенаправления на внутренний порт Docker.
nft -f - <<'RULES'
table inet video_bot {
    chain outbound {
        type filter hook output priority -110; policy drop;
        ct state established,related accept
        ip daddr 127.0.0.11 meta l4proto { tcp, udp } th dport 53 accept
        ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 168.63.129.16, 169.254.0.0/16, 172.16.0.0/12, 192.0.0.0/24, 192.0.2.0/24, 192.88.99.0/24, 192.168.0.0/16, 198.18.0.0/15, 198.51.100.0/24, 203.0.113.0/24, 224.0.0.0/3 } reject
        ip6 daddr { 2001::/23, 2001:db8::/32, 2002::/16 } reject
        meta nfproto ipv4 accept
        ip6 daddr 2000::/3 accept
        reject
    }
}
RULES
exec su-exec botuser /telegram-bot
