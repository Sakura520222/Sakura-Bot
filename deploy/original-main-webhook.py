#!/usr/bin/env python3
"""Switch the original :8081 service to Webhook or upgrade its existing Webhook application."""

import argparse
from dataclasses import dataclass, field
import hashlib
import ipaddress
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
TRUSTED_PROXIES = "TRUSTED_PROXIES"
COMPOSE_IMAGE = "SAKURA_BOT_IMAGE"
MYSQL_CONTAINER_ENV = "SAKURA_CUTOVER_MYSQL_CONTAINER"
SETTINGS = {TRANSPORT, MAIN_URL, MAIN_SECRET}
ASSIGNMENT = re.compile(rb"^([ \t]*(?:export[ \t]+)?([A-Z0-9_]+)[ \t]*=[ \t]*)([^\r\n]*)(\r?\n)?$")
BOT_TOKEN = re.compile(r"([1-9][0-9]*):[a-zA-Z0-9_-]+")


class CutoverError(Exception):
    pass


def run(*args, data=None, timeout=20, env=None):
    try:
        return subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              check=True, timeout=timeout, env=env).stdout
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
            raise CutoverError(f"duplicate setting: {key}")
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
    if not SETTINGS.issubset(settings) or set(settings) - (SETTINGS | {TRUSTED_PROXIES}) or settings[TRANSPORT] != "webhook":
        raise CutoverError("replacement settings require the three main Bot Webhook keys and may include TRUSTED_PROXIES")
    endpoint = urlsplit(settings[MAIN_URL])
    if endpoint.scheme != "https" or not endpoint.hostname or endpoint.username is not None or endpoint.query or endpoint.fragment or endpoint.path != "/webhooks/telegram/bot/main":
        raise CutoverError("the main Webhook endpoint must be HTTPS and use /webhooks/telegram/bot/main")
    if not re.fullmatch(r"[a-zA-Z0-9_-]{32,256}", settings[MAIN_SECRET]):
        raise CutoverError("the main Webhook needs a dedicated secret")
    if TRUSTED_PROXIES in settings:
        try:
            values = settings[TRUSTED_PROXIES].split(",")
            proxies = [ipaddress.ip_network(value.strip(), strict=False) for value in values]
            if any("%" in value for value in values) or any(proxy.prefixlen == 0 for proxy in proxies):
                raise ValueError("unbounded or scoped proxy address")
        except ValueError:
            raise CutoverError("TRUSTED_PROXIES requires specific proxy IP addresses or CIDRs") from None
        settings[TRUSTED_PROXIES] = ",".join(dict.fromkeys(str(proxy) for proxy in proxies))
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


def image_revision(labels, description):
    if "org.sakura.source.sha256" in labels:
        digest = labels["org.sakura.source.sha256"]
        if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest):
            raise CutoverError(f"the {description} image has an invalid source SHA-256")
        return digest
    revision = labels.get("org.opencontainers.image.revision", "")
    if not isinstance(revision, str) or not re.fullmatch(r"(?:[0-9a-f]{40}|[0-9a-f]{64})", revision):
        raise CutoverError(f"the {description} image does not identify its source revision")
    return revision


def image_and_compose(container):
    labels = container["Config"]["Labels"]
    revision = image_revision(labels, "running")
    if compose("config", "--hash", SERVICE).decode().split() != [SERVICE, labels.get("com.docker.compose.config-hash")]:
        raise CutoverError("the current Compose definition differs from the running service")
    require_image(container["Image"])
    return revision


def require_image(image_id):
    services = json.loads(compose("config", "--format", "json", SERVICE))["services"]
    configured = services.get(SERVICE, {}).get("image")
    if not configured or run("docker", "image", "inspect", "-f", "{{.Id}}", configured).decode().strip() != image_id:
        raise CutoverError("Compose would start a different image")


def mysql_container():
    name = os.environ.get(MYSQL_CONTAINER_ENV, "")
    if name and not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,127}", name):
        raise CutoverError("invalid MySQL container name")
    return name


def mysql_command(program):
    name = mysql_container()
    if not name:
        return (program,)
    credentials = """program=$1
shift
if [ -n "$MYSQL_ROOT_PASSWORD_FILE" ] && [ -r "$MYSQL_ROOT_PASSWORD_FILE" ]; then
    MYSQL_ROOT_PASSWORD=$(cat "$MYSQL_ROOT_PASSWORD_FILE")
fi
[ -n "$MYSQL_ROOT_PASSWORD" ]
export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
exec "$program" --protocol=socket -uroot "$@"
"""
    return ("docker", "exec", name, "sh", "-ec", credentials, "sakura-mysql", program)


def verify_database_target(current, env):
    name = mysql_container()
    if not name:
        return
    if env.get("MYSQL_HOST") != name or env.get("MYSQL_PORT", "3306") != "3306":
        raise CutoverError("the selected MySQL container differs from the application's database endpoint")
    labels = current["Config"]["Labels"]
    files = os.environ.get("COMPOSE_FILE", "")
    separator = os.environ.get("COMPOSE_PATH_SEPARATOR", os.pathsep)
    if (not files or not separator
            or os.environ.get("COMPOSE_PROJECT_NAME") != labels.get("com.docker.compose.project")
            or [str(Path(path).resolve()) for path in files.split(separator)]
            != labels.get("com.docker.compose.project.config_files", "").split(",")):
        raise CutoverError("select the original container's complete Compose project and file list")
    database, = json.loads(run("docker", "inspect", "--type", "container", name))
    networks = current.get("NetworkSettings", {}).get("Networks", {})
    if (database.get("Name") != "/" + name
            or not database.get("State", {}).get("Running")
            or not networks.keys() & database.get("NetworkSettings", {}).get("Networks", {}).keys()):
        raise CutoverError("the selected MySQL container is unavailable on the original service network")


def mysql(sql, database):
    return run(*mysql_command("mysql"), "-N", "-B", database, "-e", sql).decode().strip()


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


@dataclass(frozen=True)
class Candidate:
    image_id: str
    revision: str
    original: bytes = field(repr=False)
    replacement: bytes = field(repr=False)
    original_compose: dict = field(repr=False)
    replacement_compose: dict = field(repr=False)


def compose_config(**kwargs):
    # Keep the env_file paths in the comparison. The cutover writes the
    # approved transport keys into data/.env before recreating the service.
    return json.loads(compose("config", "--no-env-resolution", "--format", "json", **kwargs))


def inspect_candidate(plan, image, expected_id):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._/:-]{0,254}", image) or not re.fullmatch(r"sha256:[a-f0-9]{64}", expected_id):
        raise CutoverError("provide a local candidate image and its full SHA-256 image ID")
    target, original = json.loads(run("docker", "image", "inspect", image, plan.container["Image"]))
    if target["Id"] != expected_id or original["Id"] != plan.container["Image"]:
        raise CutoverError("the local candidate image ID differs from the approved image")
    revision = image_revision(target["Config"].get("Labels") or {}, "candidate")
    for key in ("Os", "Architecture"):
        if target.get(key) != original.get(key):
            raise CutoverError("the candidate platform differs from the running image")
    for key in ("Entrypoint", "Cmd", "Healthcheck", "User", "Env", "WorkingDir", "Volumes", "ExposedPorts"):
        if target["Config"].get(key) != original["Config"].get(key):
            raise CutoverError(f"the candidate image changes the original runtime field {key}")

    env_path = Path(".env")
    if not env_path.is_file() or env_path.is_symlink():
        raise CutoverError("the original Compose .env must be a regular file")
    before = env_path.read_bytes()
    active = compose_config()
    configured = active["services"][SERVICE]["image"]
    if dotenv(before).get(COMPOSE_IMAGE) != configured or COMPOSE_IMAGE in os.environ:
        raise CutoverError("Compose must select the image through the original .env")
    after = updated_config(before, {COMPOSE_IMAGE: image})
    proposed = compose_config(env={**os.environ, COMPOSE_IMAGE: image})
    # Compare all services and infrastructure after undoing only the image selection.
    if proposed["services"][SERVICE].get("image") != image:
        raise CutoverError("Compose would not select the candidate image")
    proposed["services"][SERVICE]["image"] = configured
    if proposed != active:
        raise CutoverError("the Compose change affects more than the original service image")
    proposed["services"][SERVICE]["image"] = image
    return Candidate(expected_id, revision, before, after, active, proposed)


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
    verify_database_target(current, env)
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
    if already_switched and TRUSTED_PROXIES in settings and env.get(TRUSTED_PROXIES) != settings[TRUSTED_PROXIES]:
        raise CutoverError("the running Webhook service uses a different TRUSTED_PROXIES setting")
    if not already_switched and (main_url or mode != "mtproto" or env.get(TRANSPORT) != "mtproto"):
        raise CutoverError("the main Bot is outside the original native receive mode")
    since, last, now = map(int, (since, last, now))
    observed = (last - since) // 1000 if since > 0 and last >= since else -1
    plan = Plan(current, revision, database, int(bot.group(1)), main, qa, qa_url, settings[MAIN_URL],
                original, updated_config(original, settings), Observation(mode, observed, now - last, pending))
    if not qa_consumer_active(plan):
        raise CutoverError("the original QA Webhook has no active local consumer")
    return plan


def replace_config(before, after, path=Path("data/.env")):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or path.read_bytes() != before:
        raise CutoverError(f"{path} changed during the cutover")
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


def replace_configs(plan, candidate, *, restore=False):
    changes = [(Path("data/.env"), plan.original, plan.replacement)]
    if candidate:
        changes.append((Path(".env"), candidate.original, candidate.replacement))
    applied = []
    try:
        for path, before, after in changes:
            if restore:
                before, after = after, before
            applied.append((path, before, after))
            replace_config(before, after, path)
    except (Exception, KeyboardInterrupt):
        for path, before, after in reversed(applied):
            if path.is_file() and not path.is_symlink() and path.read_bytes() == after:
                replace_config(after, before, path)
        raise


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


def check_replacement(plan, candidate):
    if candidate and compose_config() != candidate.replacement_compose:
        raise CutoverError("the candidate Compose configuration changed during the cutover")
    require_image(candidate.image_id if candidate else plan.container["Image"])


def recreate(plan, candidate=None):
    check_replacement(plan, candidate)
    compose("up", "-d", "--no-deps", "--force-recreate", "--no-build", "--pull", "never", SERVICE, timeout=110)


def wait_for_health(plan, candidate=None):
    image_id = candidate.image_id if candidate else plan.container["Image"]
    revision = candidate.revision if candidate else plan.revision
    deadline = time.monotonic() + 110
    while time.monotonic() < deadline:
        try:
            current = inspect_container()
            live = json_request(HEALTH + "/api/health/live")["data"]
            checks = json_request(HEALTH + "/api/health/ready")["data"]["checks"]
            if current["Image"] == image_id and live["revision"] == revision and checks["mysql"] == checks["redis"] == "ok":
                return current
        except (CutoverError, OSError, ValueError, KeyError):
            pass
        time.sleep(2)
    raise CutoverError("the original service did not pass health checks")


def wait_for_receivers(plan, expected_mode, *, receipt_after_ms=None):
    expected_url = plan.main_url if expected_mode == "webhook" else ""
    # Allow one provider retry after the worker's one-minute retry delay.
    deadline = time.monotonic() + (90 if expected_mode == "webhook" else 45)
    upstream = "unavailable"
    awaiting_delivery = None
    while time.monotonic() < deadline:
        awaiting_delivery = None
        try:
            main, pending = receiver(plan.main_token)
        except CutoverError:
            time.sleep(2)
            continue
        if main and main != expected_url:
            raise CutoverError("Telegram reports a different main Webhook endpoint")
        upstream = "webhook" if main else "unset"
        if main == expected_url:
            try:
                qa, _ = receiver(plan.qa_token)
                mode = mysql(f"SELECT mode FROM main_bot_transport WHERE bot_id={plan.bot}", plan.database)
                active = qa == plan.qa_url and mode == expected_mode and qa_consumer_active(plan)
                delivered = active and expected_mode == "webhook" and (
                    webhook_delivery_received(plan) if receipt_after_ms is None else webhook_delivery_received(plan, receipt_after_ms)
                )
            except CutoverError:
                time.sleep(2)
                continue
            if active:
                if expected_mode == "mtproto":
                    print(f"main={mode} pending={pending} qa=webhook qa_worker=active")
                    return True
                if delivered:
                    print(f"main={mode} pending={pending} qa=webhook qa_worker=active main_delivery=received")
                    return True
                awaiting_delivery = pending
                if pending == 0:
                    break
        time.sleep(2)
    if awaiting_delivery is not None:
        print(f"main=webhook pending={awaiting_delivery} qa=webhook qa_worker=active main_delivery=awaiting_receipt")
        return False
    try:
        mode = mysql(f"SELECT mode FROM main_bot_transport WHERE bot_id={plan.bot}", plan.database)
    except CutoverError:
        mode = "unavailable"
    if mode not in {"mtproto", "webhook"}:
        mode = "unavailable"
    raise CutoverError(f"the original receivers did not confirm {expected_mode} mode "
                       f"(main database mode={mode}, Telegram receiver={upstream})")


def webhook_delivery_received(plan, after_ms=None):
    # Capture follows Webhook token validation, including metadata-only receipts.
    # Compare with the active receiver's epoch so an earlier attempt cannot prove delivery.
    cutoff = "" if after_ms is None else f" AND u.created_ms>{int(after_ms)}"
    return mysql(
        "SELECT EXISTS(SELECT 1 FROM main_bot_transport t JOIN original_main_updates u ON u.bot_id=t.bot_id "
        f"WHERE t.bot_id={plan.bot} AND t.mode='webhook' AND u.created_ms>=t.changed_ms{cutoff})",
        plan.database,
    ) == "1"


def report_webhook_processing(plan):
    # Receipt capture and the two processing paths may complete separately.
    # This bounded diagnostic must never affect the delivery verdict.
    original_statuses = {"pending", "dispatching", "delivered", "ignored", "discarded", "uncertain"}
    managed_statuses = {"pending", "working", "sending", "done", "ignored", "failed", "unknown",
                        "rejected", "invalid", "expired", "not_recorded"}
    report = {"sampled": 0, "original": {}, "managed": {}}
    try:
        rows = mysql(
            "SELECT o.status,COALESCE(i.status,'not_recorded'),COUNT(*) FROM ("
            "SELECT u.bot_id,u.update_id,u.status,t.changed_ms FROM main_bot_transport t "
            "JOIN original_main_updates u ON u.bot_id=t.bot_id "
            f"WHERE t.bot_id={plan.bot} AND t.mode='webhook' AND u.created_ms>=t.changed_ms "
            "ORDER BY u.update_id DESC LIMIT 100) o "
            "LEFT JOIN telegram_webhook_inbox i ON i.account_id='main' AND i.bot_id=o.bot_id "
            "AND i.update_id=o.update_id AND i.created_at>=o.changed_ms "
            "GROUP BY o.status,COALESCE(i.status,'not_recorded')",
            plan.database,
        )
        for row in rows.splitlines():
            original, managed, raw_count = row.split("\t")
            count = int(raw_count)
            if original not in original_statuses or managed not in managed_statuses or count < 1 or report["sampled"] + count > 100:
                raise ValueError("invalid Webhook processing sample")
            report["sampled"] += count
            for family, status in (("original", original), ("managed", managed)):
                counts = report[family]
                counts[status] = counts.get(status, 0) + count
    except (CutoverError, ValueError):
        print("main_processing_sample=unavailable")
        return
    print("main_processing_sample=" + json.dumps(report, sort_keys=True, separators=(",", ":")))


def qa_consumer_active(plan):
    # Match activeQAConsumer in internal/telegram/botingress/qa_consumers.go.
    bot = int(BOT_TOKEN.fullmatch(plan.qa_token).group(1))
    return mysql(
        f"SELECT EXISTS(SELECT 1 FROM telegram_qa_consumers WHERE bot_id={bot} "
        "AND IS_USED_LOCK(CONCAT('qa38:',owner_id)) IS NOT NULL)", plan.database
    ) == "1"


def queues_clear(plan):
    return mysql(
        "SELECT (SELECT COUNT(*) FROM original_main_updates "
        f"WHERE bot_id={plan.bot} AND status IN ('pending','dispatching'))+"
        "(SELECT COUNT(*) FROM telegram_webhook_inbox "
        f"WHERE account_id='main' AND bot_id={plan.bot} AND status IN ('pending','working','sending'))",
        plan.database
    ) == "0"


def reviewed_rules_clear(plan):
    can_review = mysql(
        "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() "
        "AND table_name='forwarding_rules' AND column_name='filters_json'", plan.database
    )
    return can_review == "0" or mysql(
        "SELECT COUNT(*) FROM forwarding_rules WHERE enabled=TRUE "
        "AND JSON_UNQUOTE(JSON_EXTRACT(filters_json,'$.require_review'))='true'", plan.database
    ) == "0"


def backup_candidate(plan, candidate, backup):
    (backup / "compose.env").write_bytes(candidate.original)
    (backup / "previous-image-id").write_text(plan.container["Image"] + "\n", encoding="ascii")
    (backup / "previous-revision").write_text(plan.revision + "\n", encoding="ascii")
    webui = backup / "webui"
    webui.mkdir()
    run("docker", "cp", plan.container["Id"] + ":/app/web/dist/.", str(webui), timeout=45)
    index = webui / "index.html"
    if not index.is_file() or index.is_symlink():
        raise CutoverError("the backup does not include the served WebUI")
    verify_webui(plan.container, hashlib.sha256(index.read_bytes()).hexdigest())
    archive = backup / "database.sql.gz"
    scratch = backup / "database.sql.gz.part"
    try:
        run("timeout", "--kill-after=10s", "300s", "bash", "-o", "pipefail", "-c",
            'out=$1; shift; "$@" | gzip -1 > "$out"', "sakura-backup", str(scratch),
            *mysql_command("mysqldump"), "--single-transaction", "--quick", "--skip-lock-tables",
            "--no-tablespaces", "--hex-blob", "--set-gtid-purged=OFF", plan.database, timeout=320)
        if not scratch.stat().st_size:
            raise CutoverError("the database backup is empty")
        run("gzip", "-t", str(scratch), timeout=60)
        scratch.rename(archive)
    finally:
        scratch.unlink(missing_ok=True)


def verify_webui(container, expected=None):
    if expected is None:
        expected = run("docker", "exec", container["Id"], "sha256sum", "/app/web/dist/index.html").decode().split()[0]
    for path in ("/login", "/wiki"):
        with urlopen(HEALTH + path, timeout=8) as response:
            index = response.read(256 * 1024)
        if hashlib.sha256(index).hexdigest() != expected:
            raise CutoverError(f"{path} does not serve the selected WebUI build")
    script = re.search(rb'<script\b[^>]*\bsrc="(/assets/[a-zA-Z0-9_.-]+\.js)"', index)
    if not script:
        raise CutoverError("the WebUI index does not reference its JavaScript entry")
    with urlopen(HEALTH + script[1].decode(), timeout=8) as response:
        if response.headers.get_content_type() not in {"text/javascript", "application/javascript"} or not response.read(1):
            raise CutoverError("the WebUI JavaScript entry is unavailable")


def recover(plan, candidate=None, backup=None):
    if receiver(plan.main_token)[0]:
        raise CutoverError("the main Webhook is registered; preserve its configuration and queue")
    if Path("data/.env").read_bytes() != plan.replacement:
        raise CutoverError("data/.env changed after publication; verify the current configuration")
    if candidate and Path(".env").read_bytes() != candidate.replacement:
        raise CutoverError("the Compose .env changed after publication")
    check_replacement(plan, candidate)
    restart = candidate
    try:
        compose("stop", "-t", "30", SERVICE, timeout=50)
        can_restore = not receiver(plan.main_token)[0] and queues_clear(plan) and (
            not candidate or reviewed_rules_clear(plan)
        )
        if can_restore:
            replace_configs(plan, candidate, restore=True)
            restart = None
    finally:
        if candidate and restart is None and compose_config() != candidate.original_compose:
            raise CutoverError("the restored Compose configuration differs from the original service")
        recreate(plan, restart)
    if not can_restore:
        raise CutoverError("the replacement receiver was restarted to preserve pending delivery or review rules")
    current = wait_for_health(plan)
    if candidate:
        webui = backup / "webui"
        run("docker", "cp", str(webui) + "/.", current["Id"] + ":/app/web/dist/", timeout=45)
        verify_webui(current, hashlib.sha256((webui / "index.html").read_bytes()).hexdigest())
    wait_for_receivers(plan, "mtproto")
    print("Original MTProto configuration restored")


def apply(settings, image=None, image_id=None):
    import fcntl
    backups = Path("backups")
    backups.mkdir(mode=0o700, exist_ok=True)
    with (backups / "original-main-cutover.lock").open("a", encoding="utf-8") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        plan = inspect_plan(settings)
        if not plan.observation.ready:
            raise CutoverError("the original receiver is no longer ready")
        candidate = inspect_candidate(plan, image, image_id) if image else None
        backup = Path(tempfile.mkdtemp(prefix="main-webhook-cutover-", dir=backups))
        (backup / "data.env").write_bytes(plan.original)
        (backup / "data.env").chmod(0o600)
        if candidate:
            backup_candidate(plan, candidate, backup)
        print(f"Configuration backup: {backup.resolve()}", flush=True)
        prepare(plan)
        before = inspect_container()
        if (before["Id"] != plan.container["Id"]
                or before["State"]["StartedAt"] != plan.container["State"]["StartedAt"]
                or image_and_compose(before) != plan.revision):
            raise CutoverError("the original service changed after preparation")
        replace_configs(plan, candidate)
        try:
            check_replacement(plan, candidate)
        except (Exception, KeyboardInterrupt):
            replace_configs(plan, candidate, restore=True)
            raise
        try:
            recreate(plan, candidate)
            current = wait_for_health(plan, candidate)
            delivered = wait_for_receivers(plan, "webhook")
            if candidate:
                verify_webui(current)
        except (Exception, KeyboardInterrupt):
            recover(plan, candidate, backup)
            raise
        revision = candidate.revision if candidate else plan.revision
        report_webhook_processing(plan)
        if delivered:
            print(f"Cutover verified on the original :8081 image {revision}")
            return 0
        print(f"Webhook registered on the original :8081 image {revision}; awaiting its first authenticated receipt")
        return 2


def application_schema(plan):
    value = mysql("SELECT MAX(version) FROM schema_migrations", plan.database)
    if not value.isdecimal():
        raise CutoverError("the original database schema version is unavailable")
    return int(value)


def require_no_host_update():
    import shutil

    if Path("data/.image_update_request").exists():
        raise CutoverError("the host already has a pending image update")
    systemctl = shutil.which("systemctl")
    if systemctl and subprocess.run(
            [systemctl, "is-active", "--quiet", "sakura-image-deploy.service"],
            check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=8,
    ).returncode == 0:
        raise CutoverError("the host image updater is already running")


def inspect_application_upgrade(settings, image, image_id, current_image_id, source_schema):
    require_no_host_update()
    plan = inspect_plan(settings)
    if plan.observation.mode != "webhook":
        raise CutoverError("application upgrades require the existing main Webhook receiver")
    if plan.container["Image"] != current_image_id or application_schema(plan) != source_schema:
        raise CutoverError("the running image or database schema differs from the rehearsed source")
    candidate = inspect_candidate(plan, image, image_id)
    if candidate.image_id == plan.container["Image"]:
        raise CutoverError("the candidate image is already running")
    return plan, candidate


def container_started_ms(container):
    from datetime import datetime

    try:
        raw = container["State"]["StartedAt"]
        if not isinstance(raw, str):
            raise ValueError("invalid start time")
        started = datetime.fromisoformat(raw.replace("Z", "+00:00"))
        if started.tzinfo is None or started.year < 1970:
            raise ValueError("invalid start time")
        return int(started.timestamp() * 1000)
    except (KeyError, TypeError, ValueError):
        raise CutoverError("the container start time is unavailable") from None


def application_upgrade(settings, image, image_id, current_image_id, source_schema, target_schema, *, check_only):
    """Use the already-rehearsed application/schema pair without switching Telegram transport."""
    import fcntl

    if check_only:
        plan, candidate = inspect_application_upgrade(settings, image, image_id, current_image_id, source_schema)
        print(f"current_revision={plan.revision} candidate_revision={candidate.revision} "
              f"schema={source_schema}->{target_schema} main=webhook qa=webhook")
        return 0

    backups = Path("backups")
    backups.mkdir(mode=0o700, exist_ok=True)
    with (backups / "original-main-cutover.lock").open("a", encoding="utf-8") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        plan, candidate = inspect_application_upgrade(settings, image, image_id, current_image_id, source_schema)
        backup = Path(tempfile.mkdtemp(prefix="application-upgrade-", dir=backups))
        (backup / "data.env").write_bytes(plan.original)
        (backup / "data.env").chmod(0o600)
        backup_candidate(plan, candidate, backup)
        print(f"Application upgrade backup: {backup.resolve()}", flush=True)

        confirmed, checked = inspect_application_upgrade(settings, image, image_id, current_image_id, source_schema)
        if (confirmed.container["Id"] != plan.container["Id"]
                or confirmed.container["State"]["StartedAt"] != plan.container["State"]["StartedAt"]
                or confirmed.original != plan.original or checked != candidate):
            raise CutoverError("the original service or approved Compose configuration changed during backup")

        root_env, data_env = Path(".env"), Path("data/.env")
        restarted = False
        try:
            replace_config(candidate.original, candidate.replacement, root_env)
            require_no_host_update()
            check_replacement(plan, candidate)
            restarted = True
            recreate(plan, candidate)
            current = wait_for_health(plan, candidate)
            if application_schema(plan) != target_schema or data_env.is_symlink() or data_env.read_bytes() != plan.original:
                raise CutoverError("the candidate schema or original application configuration differs from the plan")
            verify_webui(current)
            delivered = wait_for_receivers(plan, "webhook", receipt_after_ms=container_started_ms(current))
        except (Exception, KeyboardInterrupt):
            # Restore only the approved image. Never restore a database dump
            # over additive migrations or messages accepted after the backup.
            if restarted and (not data_env.is_file() or data_env.is_symlink() or data_env.read_bytes() != plan.original):
                raise CutoverError("verify the changed application environment before restarting") from None
            if root_env.is_file() and not root_env.is_symlink() and root_env.read_bytes() == candidate.replacement:
                replace_config(candidate.replacement, candidate.original, root_env)
            elif restarted:
                raise CutoverError("verify the Compose .env that changed during the restart") from None
            if restarted:
                if compose_config() != candidate.original_compose:
                    raise CutoverError("the restored Compose configuration differs from the original service") from None
                recreate(plan)
                previous = wait_for_health(plan)
                verify_webui(previous, hashlib.sha256((backup / "webui" / "index.html").read_bytes()).hexdigest())
                wait_for_receivers(plan, "webhook", receipt_after_ms=container_started_ms(previous))
                print("Restored the previous application image with the existing database and Webhooks", flush=True)
            raise
        print(f"Application upgrade verified: revision={candidate.revision} schema={target_schema} "
              f"new_main_receipt={'received' if delivered else 'awaiting_receipt'}")
        return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--check", action="store_true")
    mode.add_argument("--apply", action="store_true")
    parser.add_argument("--candidate-image")
    parser.add_argument("--candidate-id")
    parser.add_argument("--application-upgrade", action="store_true")
    parser.add_argument("--current-image-id")
    parser.add_argument("--source-schema", type=int)
    parser.add_argument("--target-schema", type=int)
    parser.add_argument("settings", type=Path)
    args = parser.parse_args()
    if bool(args.candidate_image) != bool(args.candidate_id):
        parser.error("--candidate-image and --candidate-id must be given together")
    application_fields = args.current_image_id, args.source_schema, args.target_schema
    if args.application_upgrade:
        if (not args.candidate_image or not re.fullmatch(r"sha256:[a-f0-9]{64}", args.current_image_id or "")
                or args.source_schema is None or args.target_schema is None
                or not 0 < args.source_schema <= args.target_schema):
            parser.error("application upgrades require both image IDs and the rehearsed source/target schemas")
    elif any(field is not None for field in application_fields):
        parser.error("application schema and current image flags require --application-upgrade")
    os.umask(0o077)
    try:
        settings = private_settings(args.settings)
        if args.application_upgrade:
            return application_upgrade(settings, args.candidate_image, args.candidate_id, args.current_image_id,
                                       args.source_schema, args.target_schema, check_only=args.check)
        plan = inspect_plan(settings)
        candidate = inspect_candidate(plan, args.candidate_image, args.candidate_id) if args.candidate_image else None
        check = plan.observation
        if check.mode == "webhook":
            if candidate and candidate.image_id != plan.container["Image"]:
                raise CutoverError("the main receiver already uses Webhook; upgrade the image through the original Compose service")
            delivered = webhook_delivery_received(plan)
            report_webhook_processing(plan)
            print(f"revision={plan.revision} main=webhook pending={check.pending} qa=webhook "
                  f"main_delivery={'received' if delivered else 'awaiting_receipt'}")
            return 0 if delivered else 2
        print(f"revision={plan.revision} mode={check.mode} pending={check.pending} "
              f"observed_seconds={check.observed_seconds} heartbeat_lag_ms={check.lag_ms} ready={check.ready}",
              flush=True)
        if candidate:
            print(f"candidate_revision={candidate.revision} candidate_id={candidate.image_id}", flush=True)
        if not check.ready:
            return 2
        if args.apply:
            return apply(settings, args.candidate_image, args.candidate_id)
        return 0
    except CutoverError as exc:
        print(str(exc), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130
    except Exception as exc:
        print(f"Original main Bot cutover failed ({type(exc).__name__})", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
