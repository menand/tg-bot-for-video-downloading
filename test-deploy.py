"""Проверка с локальным Git и одноразовыми контейнерами, без настоящего Telegram."""

import io
import os
from pathlib import Path
import subprocess
import tempfile
from unittest.mock import patch
from urllib.parse import parse_qs

import deploy


def commit(source, dockerfile):
    (source / "Dockerfile").write_text("FROM alpine:3.25.1\nARG DEPLOY_COMMIT\n" + dockerfile)
    git = ["git", "-C", str(source)]
    subprocess.run(git + ["add", "Dockerfile", "docker-compose.yml"], check=True)
    subprocess.run(git + ["-c", "user.name=Тест", "-c", "user.email=test@example.invalid",
                          "commit", "-qm", "Тест"], check=True)
    return deploy.run(*git, "rev-parse", "HEAD")


def check(root):
    source = root / "origin"
    deploy.run("git", "init", "-q", "-b", "main", str(source))
    (source / "docker-compose.yml").write_text("""
services:
  bot:
    build: .
    network_mode: none
    stop_grace_period: 1s
""")
    good = 'CMD ["sh", "-c", "echo 2026/12/31 12:00:00.000000 Бот запущен \'(admin=42)\' getUpdates OK; exec sleep 300"]\n'
    old = commit(source, good.replace(" getUpdates OK", ""))
    project = "video-test-" + root.name.lower().replace("_", "-")
    deploy.run("git", "clone", "-q", str(source), project)
    os.chdir(project)
    Path(".env").write_text("TELEGRAM_BOT_TOKEN=test\nADMIN_CHAT_ID=42\n")
    Path(".git/info/exclude").write_text(".env\n")
    compose = ["docker", "compose", "-p", project]
    image = project + "-bot"
    messages = []

    def telegram(url, body, timeout):
        data = parse_qs(body.decode())
        assert data["chat_id"] == ["42"] and "test" not in data["text"][0]
        messages.append(data["text"][0])
        return io.BytesIO(b'{"ok":true}')

    def current():
        return deploy.run(*compose, "ps", "-q", "bot")

    try:
        deploy.run(*compose, "up", "-d", "--build")
        first = current()
        with patch.object(deploy, "PROJECT", project), patch.object(deploy, "IMAGE", image), \
                patch.object(deploy, "COMPOSE", compose + ["-f", "-"]), patch.object(deploy, "urlopen", telegram):
            assert deploy.deploy() == 0 and not messages
            broken = commit(source, "RUN false\n")
            assert deploy.deploy() == 1 and current() == first and len(messages) == 1
            assert deploy.FAILED.read_text() == broken
            assert deploy.deploy() == 0 and current() == first and len(messages) == 1
            commit(source, 'CMD ["false"]\n')
            assert deploy.deploy() == 1 and current() and current() != first
            assert deploy.run("git", "rev-parse", "HEAD") == old and "откат" in messages[-1]
            assert len(messages) == 2 and "запуск" in messages[-1]
            restored = current()
            assert deploy.deploy() == 0 and current() == restored and len(messages) == 2
            with patch.object(deploy.time, "time", return_value=deploy.FAILED.stat().st_mtime + 3600):
                assert deploy.deploy() == 1 and current() != restored and "откат" in messages[-1]
            # Конфликт после готовности должен вызвать откат даже при быстром росте журнала.
            conflict = "sleep 3; echo 2026/12/31 12:00:03.000000 [poll] Telegram отклонил getUpdates: conflict; seq 1 300; "
            commit(source, good.replace("exec sleep", conflict + "exec sleep"))
            assert deploy.deploy() == 1 and deploy.run("git", "rev-parse", "HEAD") == old
            assert len(messages) == 4 and "откат" in messages[-1] and "Telegram" in messages[-1] and current()
            # Контейнер заменён, но обновить HEAD не успели. Первая попытка отката не удалась.
            pending = deploy.run("git", "-C", str(source), "rev-parse", "HEAD")
            deploy.PENDING.write_text(f"{old} {pending}")
            deploy.run("docker", "tag", image + ":candidate", image)
            deploy.run(*compose, "up", "-d", "--no-build", "--force-recreate", "bot")
            before = current()
            spec = Path("docker-compose.yml")
            original_spec = spec.read_bytes()
            spec.write_text("незавершённое слияние")
            with patch.object(deploy, "start", side_effect=RuntimeError("сбой запуска")):
                assert deploy.deploy() == 1 and deploy.PENDING.read_text() == f"{old} {pending}"
            assert before
            assert deploy.deploy() == 1 and not deploy.PENDING.exists()
            assert spec.read_text() == "незавершённое слияние"
            spec.write_bytes(original_spec)
            assert current() and current() != before and deploy.run("git", "rev-parse", "HEAD") == old
            assert deploy.run("docker", "inspect", "-f", "{{.Image}}", current()) == deploy.run(
                "docker", "image", "inspect", "-f", "{{.Id}}", image + ":rollback")
            assert "прервано" in messages[-1] and "откат" in messages[-1]
            new = commit(source, "ENV VERSION=2\n" + good.replace("exec sleep", "seq 1 300; exec sleep"))
            assert deploy.deploy() == 0 and deploy.run("git", "rev-parse", "HEAD") == new
            assert new[:8] in messages[-1] and not deploy.PENDING.exists()
            last = current()
            assert deploy.deploy() == 0 and current() == last and len(messages) == 7
            # Прерывание после записи HEAD уже не требует отката.
            deploy.PENDING.write_text(new)
            assert deploy.deploy() == 0 and not deploy.PENDING.exists() and current() == last

            # Git успел обновить HEAD до таймаута, проверенный контейнер должен остаться.
            new = commit(source, "ENV VERSION=3\n" + good)
            run = deploy.run

            def timeout_after_merge(*args, **kwargs):
                result = run(*args, **kwargs)
                if args[:2] == ("git", "merge"):
                    raise subprocess.TimeoutExpired(args, 60)
                return result

            with patch.object(deploy, "run", timeout_after_merge):
                assert deploy.deploy() == 0 and run("git", "rev-parse", "HEAD") == new
            assert run("docker", "inspect", "-f", "{{.Image}}", current()) == run(
                "docker", "image", "inspect", "-f", "{{.Id}}", image + ":candidate")
            assert new[:8] in messages[-1] and not deploy.PENDING.exists()
            last = current()
            assert deploy.deploy() == 0 and current() == last and len(messages) == 8
            original = Path(".env").read_text()
            for value in ("-77", "0", "группа"):
                Path(".env").write_text(f"TELEGRAM_BOT_TOKEN=test\nADMIN_CHAT_ID={value}\n")
                with patch.object(deploy, "urlopen") as send:
                    deploy.notify("Проверка получателя")
                    send.assert_not_called()
            Path(".env").write_text(original)
            for name in (".env", "data/bot-settings.json"):
                file = source / name
                file.parent.mkdir(exist_ok=True)
                file.write_text("test")
                deploy.run("git", "-C", str(source), "add", "-f", name)
                commit(source, good)
                assert deploy.deploy() == 1 and current() == last and "проверка GitHub" in messages[-1]
                assert Path(".env").read_text() == original and deploy.run("git", "rev-parse", "HEAD") == new
                deploy.run("git", "-C", str(source), "rm", "--cached", name)
    finally:
        deploy.run(*compose, "down", "-t", "1")
        subprocess.run(["docker", "image", "rm", image, image + ":rollback", image + ":candidate"])
        os.chdir(root)


with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    os.chdir(root)
    check(root)
    print("Проверки автодеплоя прошли успешно.")
