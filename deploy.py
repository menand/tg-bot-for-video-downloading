"""Запускать из каталога проекта на VPS. HEAD отмечает последний успешный деплой."""

import fcntl
import json
import os
from pathlib import Path
import subprocess
import sys
import time
from urllib.parse import urlencode
from urllib.request import urlopen


PROJECT = Path.cwd().name
IMAGE = PROJECT + "-bot"
PENDING = Path(".git/video-deploy.pending")
FAILED = Path(".git/video-deploy.failed")
COMPOSE = ["docker", "compose", "-p", PROJECT, "-f", "-"]


def run(*args, data=None, timeout=60):
    return subprocess.run(args, input=data, stdout=subprocess.PIPE, check=True,
                          timeout=timeout).stdout.decode().strip()


def notify(text):
    print(text, flush=True)
    try:
        # Читаем .env по правилам Compose. Токен не попадает в аргументы процесса и журнал.
        config = run(*COMPOSE, "config", "--format", "json",
                     data=b"services: {bot: {image: unused, env_file: .env}}")
        env = json.loads(config)["services"]["bot"]["environment"]
        admin = env.get("ADMIN_CHAT_ID") or "0"
        if not admin.isascii() or not admin.isdecimal() or not 0 < int(admin) < 2**63:
            return
        url = "https://api.telegram.org/bot" + env["TELEGRAM_BOT_TOKEN"] + "/sendMessage"
        body = urlencode({"chat_id": admin, "text": text}).encode()
        with urlopen(url, body, timeout=10) as response:
            if not json.load(response)["ok"]:
                raise ValueError()
    except Exception as err:
        print("Не удалось отправить уведомление в Telegram:", type(err).__name__)


def start(spec, tag):
    run("docker", "tag", IMAGE + ":" + tag, IMAGE)
    run(*COMPOSE, "up", "-d", "--no-build", "--pull", "never", "--force-recreate", "bot",
        data=spec, timeout=120)
    cid = run(*COMPOSE, "ps", "-aq", "bot", data=spec)
    # Холодный старт yt-dlp и первый длинный запрос getUpdates могут занять по минуте.
    deadline = time.monotonic() + 150
    ready = None
    while time.monotonic() < deadline:
        status = run("docker", "inspect", "-f", "{{.State.Running}} {{.RestartCount}}", cid)
        if status != "true 0":
            raise RuntimeError("контейнер остановлен или перезапущен")
        # Контейнер пересоздан. Читаем с запуска, чтобы не потерять событие между опросами.
        logs = subprocess.check_output(["docker", "logs", cid],
                                       stderr=subprocess.STDOUT, timeout=10)
        for line in logs.splitlines():
            # Убираем дату и время Go, чтобы сравнивать только начало записи.
            message = line.split(b" ", 2)[-1]
            if message.startswith("[poll] Telegram отклонил getUpdates:".encode()):
                raise RuntimeError("Telegram отклонил получение сообщений")
            # Предыдущий образ при первом откате ещё не умеет сообщать о getUpdates.
            if (ready is None and message.startswith("Бот запущен (admin=".encode())
                    and (message.endswith(b" getUpdates OK") or tag == "rollback")):
                ready = time.monotonic()
        if ready is not None and time.monotonic() - ready >= 10:
            return
        time.sleep(2)
    raise RuntimeError("бот не подтвердил запуск за 150 секунд")


def rollback(old, new, reason):
    start(subprocess.check_output(["git", "show", old + ":docker-compose.yml"]), "rollback")
    FAILED.write_text(new)
    PENDING.unlink()
    notify(f"↩️ Видеобот. {reason}. Выполнен откат на {old[:8]}, запуск проверен.")


def deploy():
    stage = "проверка репозитория"
    try:
        if run("git", "branch", "--show-current") != "main":
            raise RuntimeError("нужна ветка main")
        old = run("git", "rev-parse", "HEAD")
        # Восстановление после прерывания между заменой контейнера и записью HEAD.
        if PENDING.exists():
            # Прежний скрипт сохранял только SHA новой версии.
            previous, _, pending = PENDING.read_text().rpartition(" ")
            if pending != old:
                stage = "откат после прерванного обновления"
                if previous and previous != old:
                    raise RuntimeError("HEAD изменился, требуется ручная проверка")
                rollback(old, pending, "Предыдущее обновление прервано")
                return 1
            PENDING.unlink()
        if run("git", "status", "--porcelain"):
            raise RuntimeError("нужна чистая ветка main")

        stage = "проверка GitHub"
        run("git", "fetch", "--quiet", "origin", "main")
        new = run("git", "rev-parse", "FETCH_HEAD")
        if new == old:
            return 0
        if FAILED.exists() and FAILED.read_text() == new and time.time() - FAILED.stat().st_mtime < 3600:
            return 0
        run("git", "merge-base", "--is-ancestor", old, new)
        if run("git", "ls-tree", "--name-only", new, "--", ".env", "data"):
            raise RuntimeError("коммит затрагивает серверные .env или data")
        stage = f"сборка и тесты {new[:8]}"
        print(f"Обновление видеобота {old[:8]} → {new[:8]}", flush=True)
        spec = subprocess.check_output(["git", "show", new + ":docker-compose.yml"])
        run(*COMPOSE, "config", "-q", data=spec)
        # В сборку попадают только файлы проверяемого коммита, без .env и data.
        archive = subprocess.check_output(["git", "archive", new])
        try:
            run("docker", "build", "--build-arg", "DEPLOY_COMMIT=" + new,
                "-t", IMAGE + ":candidate", "-", data=archive, timeout=1200)
        except subprocess.SubprocessError:
            FAILED.write_text(new)
            raise
        stage = f"сохранение версии {old[:8]}"
        cid = run("docker", "compose", "-p", PROJECT, "ps", "-q", "bot")
        previous = run("docker", "inspect", "-f", "{{.Image}}", cid)
        run("docker", "tag", previous, IMAGE + ":rollback")
        tmp = PENDING.with_suffix(".tmp")
        tmp.write_text(f"{old} {new}")
        tmp.replace(PENDING)
        stage = f"запуск {new[:8]}"
        started = False
        try:
            start(spec, "candidate")
            started = True
            # Fast-forward именно на проверенный SHA, даже если на GitHub уже есть новый пуш.
            stage = f"слияние {new[:8]}"
            run("git", "merge", "--ff-only", "--no-overwrite-ignore", new)
        except Exception as err:
            print(err, file=sys.stderr)
            reason = f"Не удалось завершить {stage}"
            if isinstance(err, RuntimeError):
                reason += f" ({err})"
            # Таймаут возможен уже после записи HEAD, например в post-merge.
            stage = f"проверка HEAD после ошибки на этапе «{stage}». Требуется ручная проверка"
            head = run("git", "rev-parse", "HEAD") if started else old
            if head == old:
                stage = f"откат на {old[:8]}. Требуется ручная проверка"
                rollback(old, new, reason)
                return 1
            if head != new:
                raise RuntimeError("HEAD изменился, требуется ручная проверка")
        PENDING.unlink()
        notify(f"✅ Видеобот обновлён {old[:8]} → {new[:8]}. Тесты и запуск прошли успешно.")
        return 0
    except Exception as err:
        print(err, file=sys.stderr)
        notify(f"❌ Видеобот. Ошибка на этапе «{stage}». Подробности в журнале VPS.")
        return 1


if __name__ == "__main__":
    os.environ["GIT_TERMINAL_PROMPT"] = "0"
    with open(".git/video-deploy.lock", "a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            sys.exit(0)
        sys.exit(deploy())
