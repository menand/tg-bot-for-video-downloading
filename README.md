# Telegram бот на Go

Бот умеет скачивать видео по ссылкам (YouTube, VK, Instagram, TikTok, Яндекс.Видео и др.) и присылать файл в чат. Написан на Go с [go-telegram/bot](https://github.com/go-telegram/bot).

## Требования

- Go 1.26+ (для проекта выбран Go 1.27.5, при GOTOOLCHAIN=auto загрузится автоматически)
- [yt-dlp](https://github.com/yt-dlp/yt-dlp) — для скачивания видео (установи отдельно)
- **ffmpeg** — обязателен для YouTube и других сайтов с раздельными видео- и аудиопотоками: бот склеивает их в mp4. **ffprobe** (опционально) — для определения длительности видео
- Токен бота от [@BotFather](https://t.me/BotFather) в Telegram

### Установка yt-dlp

- **macOS:** `brew install yt-dlp` (для YouTube также поставь `deno` — без JS-runtime yt-dlp не решает YouTube-челленджи)
- **Linux:** скачай бинарник с [релиза](https://github.com/yt-dlp/yt-dlp/releases) или `pip install 'yt-dlp[default]'` (extras ставят yt-dlp-ejs, нужный для YouTube)
- Кастомный путь: установи переменную `YT_DLP_BIN`

## Как получить токен

1. Открой Telegram и найди [@BotFather](https://t.me/BotFather)
2. Отправь команду `/newbot`
3. Введи имя и username бота
4. Скопируй выданный токен

## Запуск

```bash
go mod tidy

# Токен: положи в файл .env (он в .gitignore, в репозиторий не попадёт)
cp .env.example .env
# Отредактируй .env: вставь TELEGRAM_BOT_TOKEN и ADMIN_CHAT_ID

go run main.go
```

Либо задай переменные окружения:

```bash
TELEGRAM_BOT_TOKEN="твой_токен" ADMIN_CHAT_ID="123456789" go run main.go
```

Узнать свой Chat ID можно командой `/myid` после запуска бота.

## Переменные окружения

| Переменная | Обязательно | Описание |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` | да | Токен от @BotFather |
| `ADMIN_CHAT_ID` | нет | Telegram ID админа (для админ-команд) |
| `ALLOWED_USER_IDS` | нет | Белый список Telegram ID через запятую; если задан — скачивать могут только они (и админ); пусто — открыто для всех |
| `BOT_DEBUG` | нет | Установи `1` для debug-лога |
| `YT_DLP_BIN` | нет | Кастомный путь к yt-dlp |
| `YT_DLP_USER_AGENT` | нет | Кастомный User-Agent для yt-dlp |
| `INSTAGRAM_COOKIES_FILE` | нет | Путь к файлу сессии Instagram в формате Netscape. В Docker можно указать `/data/instagram.cookies.txt` |

Если задан `ADMIN_CHAT_ID`, владелец получает уведомления о скачиваниях **других** пользователей: при успехе — кто, ссылка, имя, размер и длительность; при неудаче — кто, ссылка и причина. Свои скачивания не уведомляются.

Если Instagram вернул пустой ответ или потребовал вход, бот может повторить скачивание с сохранённой сессией. Это работает только для прямых ссылок Instagram, которые владелец отправил боту в личном чате. Для Docker положи файл с cookies только Instagram в `./data/instagram.cookies.txt` и задай `INSTAGRAM_COOKIES_FILE=/data/instagram.cookies.txt` в `.env`. Файл должен быть доступен на чтение пользователю контейнера. При выходе из Instagram или истечении сессии потребуется обновить файл. Не отправляй его боту или в Git.

## Команды бота

- `/start` — приветствие
- `/help` — справка по командам
- `/myid` — узнать свой Telegram ID
- **Ссылка на видео** — бот скачает ролик и пришлёт файлом (страницы Яндекс.Видео бот сам разворачивает в источник — обычно это VK Видео)

### Админ-команды (доступны только если задан `ADMIN_CHAT_ID`)

- `/stats` — статистика скачиваний
- `/status` — текущее состояние (активные скачивания, версия yt-dlp)
- `/log` — получить лог-файл
- `/notify` — вкл/выкл уведомление о запуске
- `/shutdown` — остановить бота

### Ограничения

- Файлы больше 50 МБ Telegram не принимает — бот откажет
- До 3 одновременных скачиваний, остальные — «попробуй позже»
- Таймаут скачивания — 10 минут
- Качество: бот сам подбирает (обычно до 720p), при необходимости склеивает видео со звуком, чтобы файл влез в лимит Telegram

## Сборка

```bash
go build -o telegram-bot
./telegram-bot
```

## Запуск в Docker на VPS

На сервере нужны только Docker и Docker Compose. yt-dlp и ffmpeg уже в образе.

```bash
git clone <url> telegram-bot && cd telegram-bot

# Каталог данных должен принадлежать uid 1000 (botuser в контейнере):
# bind-mount не наследует владельца из образа, иначе бот уйдёт в crash-loop
mkdir -p data && chown -R 1000:1000 data

# Создай .env с токеном и admin ID
echo 'TELEGRAM_BOT_TOKEN=твой_токен
ADMIN_CHAT_ID=123456789' > .env

# Сборка и запуск
docker-compose up -d --build

# Логи
docker compose logs -f bot

# Перезапуск
docker compose restart bot

# Остановка
docker compose down

# Обновить
git pull && docker compose build --pull --no-cache && docker compose up -d
```

Версия yt-dlp пиннится в Dockerfile (`YT_DLP_VERSION`, pip-формат вида `2026.12.12`), обновляй вручную (релизы у yt-dlp выходят нерегулярно).
