#!/usr/bin/env python3
"""Switch the original :8081 Compose service to Webhook on its running image."""

import argparse
from dataclasses import dataclass, field
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit
from urllib.request import urlopen


SERVICE = "sakura-summary-bot"
HEALTH = "http://127.0.0.1:8081"
TRANSPORT = "SAKURA_MAIN_TRANSPORT"
MAIN_URL = "TELEGRAM_WEBHOOK_PUBLIC_URL"
MAIN_SECRET = "TELEGRAM_WEBHOOK_SECRET"
SETTINGS = {TRANSPORT, MAIN_URL, MAIN_SECRET}
ASSIGNMENT = re.compile(rb"^([ \t]*(?:export[ \t]+)?([A-Z0-9_]+)[ \t]*=[ \t]*)([^\r\n]*)(\r?\n)?$")
BOT_TOKEN = re.compile(r"([1-9][0-9]*):[a-zA-Z0-9_-]+")


class CutoverError(Exception):
    pass


def run(*args, data=None, timeout=20):
    try:
        return subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              check=True, timeout=timeout).stdout
    except (OSError, subprocess.SubprocessError) as exc:
        # Compose and docker exec errors can include input configuration.
        operation = " ".join(args[:2]) if args[0] == "docker" else args[0]
        raise CutoverError(f"{operation} failed ({type(exc).__name__})") from None


def json_request(url):
    with urlopen(url, timeout=8) as response:
        return json.loads(response.read(64 * 1024))


def receiver(token):
    try:
        state = json_request("https://api.telegram.org/bot" + token + "/getWebhookInfo")["result"]
        if not isinstance(state["url"], str) or type(state["pending_update_count"]) is not int or state["pending_update_count"] < 0:
            raise ValueError("invalid Telegram response")
        return state["url"], state["pending_update_count"]
    except Exception as exc:
        raise CutoverError(f"Telegram receiver check failed ({type(exc).__name__})") from None


def dotenv(raw):
    entries = {}
    # Keep the same quote and comment semantics as Config.ParseDotEnv.
    for text in raw.decode().split("\n"):
        line = text.strip().removeprefix("export ")
        if not line or line.startswith("#"):
            continue
        key, separator, value = line.partition("=")
        key, value = key.strip(), value.strip()
        if not separator or not key:
            continue
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            value = value[1:-1]
        entries[key] = value
    return entries


def updated_config(original, settings):
    pending = dict(settings)
    seen = set()
    lines = []
    newline = b"\r\n" if b"\r\n" in original else b"\n"
    for line in original.splitlines(keepends=True):
        match = ASSIGNMENT.fullmatch(line)
        key = match.group(2).decode() if match else ""
        if key in seen:
            raise CutoverError(f"duplicate setting in data/.env: {key}")
        if key in pending:
            seen.add(key)
            line = match.group(1) + pending.pop(key).encode() + (match.group(4) or b"")
        lines.append(line)
    if pending:
        if lines and not lines[-1].endswith(b"\n"):
            lines.append(newline)
        lines.extend(key.encode() + b"=" + value.encode() + newline for key, value in pending.items())
    return b"".join(lines)


def private_settings(path):
    if not path.is_file() or path.is_symlink() or stat.S_IMODE(path.stat().st_mode) != 0o600:
        raise CutoverError("the replacement settings file must be a private regular file (0600)")
    settings = dotenv(path.read_bytes())
    if set(settings) != SETTINGS or settings[TRANSPORT] != "webhook":
        raise CutoverError("replacement settings must contain only the three main Bot Webhook keys")
    endpoint = urlsplit(settings[MAIN_URL])
    if endpoint.scheme != "https" or not endpoint.hostname or endpoint.username is not None or endpoint.query or endpoint.fragment or endpoint.path != "/webhooks/telegram/bot/main":
        raise CutoverError("the main Webhook endpoint must be HTTPS and use /webhooks/telegram/bot/main")
    if not re.fullmatch(r"[a-zA-Z0-9_-]{32,256}", settings[MAIN_SECRET]):
        raise CutoverError("the main Webhook needs a dedicated secret")
    return settings


def compose(*args, **kwargs):
    return run("docker", "compose", *args, **kwargs)


def inspect_container():
    ids = compose("ps", "-q", SERVICE).decode().strip().splitlines()
    if len(ids) != 1:
        raise CutoverError("expected one running original Compose service")
    container, = json.loads(run("docker", "inspect", ids[0]))
    labels = container["Config"]["Labels"]
    if labels.get("com.docker.compose.service") != SERVICE or labels.get("com.docker.compose.project.working_dir") != str(Path.cwd().resolve()):
        raise CutoverError("the running service belongs to a different Compose project")
    bindings = container.get("HostConfig", {}).get("PortBindings", {})
    if not any(b["HostIp"] == "127.0.0.1" and b["HostPort"] == "8081"
               for group in bindings.values() for b in group or []):
        raise CutoverError("the running service does not bind the original 8081 endpoint")
    if not any(m["Type"] == "bind" and m["Destination"] == "/app/data" and Path(m["Source"]).resolve() == Path("data").resolve()
               for m in container.get("Mounts", [])):
        raise CutoverError("the running service does not use this project's data directory")
    return container


def environment(container):
    return dict(entry.split("=", 1) for entry in container["Config"]["Env"] if "=" in entry)


def image_and_compose(container):
    labels = container["Config"]["Labels"]
    revision = labels.get("org.opencontainers.image.revision", "")
    if not re.fullmatch(r"[0-9a-f]{40}", revision):
        raise CutoverError("the running image does not identify its source revision")
    if compose("config", "--hash", SERVICE).decode().split() != [SERVICE, labels.get("com.docker.compose.config-hash")]:
        raise CutoverError("the current Compose definition differs from the running service")
    require_image(container["Image"])
    return revision


def require_image(image_id):
    services = json.loads(compose("config", "--format", "json", SERVICE))["services"]
    configured = services.get(SERVICE, {}).get("image")
    if not configured or run("docker", "image", "inspect", "-f", "{{.Id}}", configured).decode().strip() != image_id:
        raise CutoverError("Compose would start a different image")


def mysql(sql, database):
    return run("mysql", "-N", "-B", database, "-e", sql).decode().strip()


@dataclass(frozen=True)
class Observation:
    mode: str
    observed_seconds: int
    lag_ms: int
    pending: int

    @property
    def ready(self):
        return self.mode == "mtproto" and 0 <= self.lag_ms <= 30000 and self.observed_seconds >= 0 and (
            self.pending == 0 or self.observed_seconds >= 86400
        )


@dataclass(frozen=True)
class Plan:
    container: dict = field(repr=False)
    revision: str
    database: str
    bot: int
    main_token: str = field(repr=False)
    qa_token: str = field(repr=False)
    qa_url: str
    main_url: str
    original: bytes = field(repr=False)
    replacement: bytes = field(repr=False)
    observation: Observation


def inspect_plan(settings):
    current = inspect_container()
    revision = image_and_compose(current)
    if json_request(HEALTH + "/api/health/live")["data"]["revision"] != revision:
        raise CutoverError("the original WebUI revision differs from its container")
    path = Path("data/.env")
    if not path.is_file() or path.is_symlink():
        raise CutoverError("data/.env must be the original regular configuration file")
    original = path.read_bytes()
    env = environment(current)
    env.update(dotenv(original))
    if env.get("SAKURA_DEPLOY_MODE") != "saas" or env.get("SAKURA_IN_PLACE", "").lower() not in {"true", "1", "on", "yes"}:
        raise CutoverError("the running service is outside the in-place SaaS mode")
    if env.get("QA_BOT_TRANSPORT") != "webhook" or not env.get("ASSISTANT_WEBHOOK_PUBLIC_URL") or not env.get("ASSISTANT_WEBHOOK_SECRET"):
        raise CutoverError("the original QA Webhook settings are incomplete")
    if env["ASSISTANT_WEBHOOK_SECRET"] == settings[MAIN_SECRET]:
        raise CutoverError("the two Webhook receivers require distinct secrets")
    main, qa = env.get("TELEGRAM_BOT_TOKEN", ""), env.get("QA_BOT_TOKEN", "")
    bot, qa_bot = BOT_TOKEN.fullmatch(main), BOT_TOKEN.fullmatch(qa)
    if not bot or not qa_bot or bot.group(1) == qa_bot.group(1):
        raise CutoverError("expected two distinct original Bot identities")
    qa_url = env["ASSISTANT_WEBHOOK_PUBLIC_URL"]
    database = env.get("MYSQL_DATABASE", "sakura_bot")
    if not re.fullmatch(r"[A-Za-z0-9_]+", database):
        raise CutoverError("invalid database name")
    if int(mysql("SELECT MAX(version) FROM schema_migrations", database)) < 46:
        raise CutoverError("the original database has not applied the V46 handover migration")
    actual_qa, _ = receiver(qa)
    main_url, pending = receiver(main)
    if actual_qa != qa_url:
        raise CutoverError("the upstream QA receiver differs from the original QA Webhook")
    mode, since, last, now = mysql(
        "SELECT mode,observed_since_ms,heartbeat_ms,FLOOR(UNIX_TIMESTAMP(NOW(6))*1000) "
        f"FROM main_bot_transport WHERE bot_id={int(bot.group(1))}", database).split()
    already_switched = mode == env.get(TRANSPORT) == "webhook" and main_url == settings[MAIN_URL] and env.get(MAIN_SECRET) == settings[MAIN_SECRET]
    if not already_switched and (main_url or mode != "mtproto" or env.get(TRANSPORT) != "mtproto"):
        raise CutoverError("the main Bot is outside the original native receive mode")
    since, last, now = map(int, (since, last, now))
    observed = (last - since) // 1000 if since > 0 and last >= since else -1
    return Plan(current, revision, database, int(bot.group(1)), main, qa, qa_url, settings[MAIN_URL],
                original, updated_config(original, settings), Observation(mode, observed, now - last, pending))


def replace_config(before, after):
    path = Path("data/.env")
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or path.read_bytes() != before:
        raise CutoverError("data/.env changed during the cutover")
    fd, scratch = tempfile.mkstemp(dir=path.parent, prefix=".sakura-main-webhook-")
    try:
        with os.fdopen(fd, "wb") as stream:
            os.fchown(stream.fileno(), info.st_uid, info.st_gid)
            os.fchmod(stream.fileno(), stat.S_IMODE(info.st_mode))
            stream.write(after)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(scratch, path)
    finally:
        Path(scratch).unlink(missing_ok=True)


def prepare(plan):
    # The V46 binary reads data/.env relative to the working directory.
    # Pass the replacement through stdin, without exposing values in exec argv.
    run("docker", "exec", "-i", plan.container["Id"], "sh", "-c", """
set -eu
umask 077
work=$(mktemp -d)
cleanup() {
    rm -f -- "$work/data/.env"
    rmdir -- "$work/data" "$work"
}
trap cleanup EXIT
mkdir "$work/data"
cat > "$work/data/.env"
cd "$work"
sakura-main --prepare-main-webhook
""", data=plan.replacement, timeout=25)


def recreate(plan):
    require_image(plan.container["Image"])
    compose("up", "-d", "--no-deps", "--force-recreate", "--no-build", "--pull", "never", SERVICE, timeout=110)


def wait_for_health(plan):
    deadline = time.monotonic() + 110
    while time.monotonic() < deadline:
        try:
            current = inspect_container()
            live = json_request(HEALTH + "/api/health/live")["data"]
            checks = json_request(HEALTH + "/api/health/ready")["data"]["checks"]
            if current["Image"] == plan.container["Image"] and live["revision"] == plan.revision and checks["mysql"] == checks["redis"] == "ok":
                return current
        except (CutoverError, OSError, ValueError, KeyError):
            pass
        time.sleep(2)
    raise CutoverError("the original service did not pass health checks")


def wait_for_receivers(plan, expected_mode):
    expected_url = plan.main_url if expected_mode == "webhook" else ""
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        try:
            main, pending = receiver(plan.main_token)
        except CutoverError:
            time.sleep(2)
            continue
        if main and main != expected_url:
            raise CutoverError("Telegram reports a different main Webhook endpoint")
        if main == expected_url:
            try:
                qa, _ = receiver(plan.qa_token)
                mode = mysql(f"SELECT mode FROM main_bot_transport WHERE bot_id={plan.bot}", plan.database)
            except CutoverError:
                time.sleep(2)
                continue
            if qa == plan.qa_url and mode == expected_mode:
                print(f"main={mode} pending={pending} qa=webhook")
                return
        time.sleep(2)
    raise CutoverError(f"the original receivers did not confirm {expected_mode} mode")


def queues_clear(plan):
    return mysql(
        "SELECT (SELECT COUNT(*) FROM original_main_updates "
        f"WHERE bot_id={plan.bot} AND status IN ('pending','dispatching'))+"
        "(SELECT COUNT(*) FROM telegram_webhook_inbox "
        f"WHERE account_id='main' AND bot_id={plan.bot} AND status IN ('pending','working','sending'))",
        plan.database
    ) == "0"


def recover(plan):
    if receiver(plan.main_token)[0]:
        raise CutoverError("the main Webhook is registered; preserve its configuration and queue")
    if Path("data/.env").read_bytes() != plan.replacement:
        raise CutoverError("data/.env changed after publication; verify the current configuration")
    require_image(plan.container["Image"])
    try:
        compose("stop", "-t", "30", SERVICE, timeout=50)
        can_restore = not receiver(plan.main_token)[0] and queues_clear(plan)
        if can_restore:
            replace_config(plan.replacement, plan.original)
    finally:
        recreate(plan)
    if not can_restore:
        raise CutoverError("the replacement receiver was restarted to preserve pending delivery")
    wait_for_health(plan)
    wait_for_receivers(plan, "mtproto")
    print("Original MTProto configuration restored")


def apply(settings):
    import fcntl
    backups = Path("backups")
    backups.mkdir(mode=0o700, exist_ok=True)
    with (backups / "original-main-cutover.lock").open("a", encoding="utf-8") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        plan = inspect_plan(settings)
        if not plan.observation.ready:
            raise CutoverError("the original receiver is no longer ready")
        backup = Path(tempfile.mkdtemp(prefix="main-webhook-same-image-", dir=backups))
        (backup / "data.env").write_bytes(plan.original)
        (backup / "data.env").chmod(0o600)
        print(f"Configuration backup: {backup.resolve()}", flush=True)
        prepare(plan)
        before = inspect_container()
        if before["Id"] != plan.container["Id"] or image_and_compose(before) != plan.revision:
            raise CutoverError("the original service changed after preparation")
        replace_config(plan.original, plan.replacement)
        try:
            recreate(plan)
            wait_for_health(plan)
            wait_for_receivers(plan, "webhook")
        except Exception:
            recover(plan)
            raise
        print(f"Cutover verified on the original :8081 image {plan.revision}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--check", action="store_true")
    mode.add_argument("--apply", action="store_true")
    parser.add_argument("settings", type=Path)
    args = parser.parse_args()
    os.umask(0o077)
    try:
        settings = private_settings(args.settings)
        plan = inspect_plan(settings)
        check = plan.observation
        if check.mode == "webhook":
            print(f"revision={plan.revision} main=webhook pending={check.pending} qa=webhook")
            return 0
        print(f"revision={plan.revision} mode={check.mode} pending={check.pending} "
              f"observed_seconds={check.observed_seconds} heartbeat_lag_ms={check.lag_ms} ready={check.ready}",
              flush=True)
        if not check.ready:
            return 2
        if args.apply:
            apply(settings)
        return 0
    except CutoverError as exc:
        print(str(exc), file=sys.stderr)
        return 1
    except Exception as exc:
        print(f"Original main Bot cutover failed ({type(exc).__name__})", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
