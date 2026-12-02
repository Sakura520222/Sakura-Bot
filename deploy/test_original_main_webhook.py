import hashlib
import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch


spec = importlib.util.spec_from_file_location("original_main_webhook", Path(__file__).with_name("original-main-webhook.py"))
cutover = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = cutover
spec.loader.exec_module(cutover)


class OriginalMainWebhookTest(unittest.TestCase):
    def test_edit_only_main_webhook_keys(self):
        original = b"# original\r\nQA_BOT_TRANSPORT=webhook\r\nexport SAKURA_MAIN_TRANSPORT='mtproto'\r\nLOCAL_FLAG=preserved"
        settings = {
            cutover.TRANSPORT: "webhook",
            cutover.MAIN_URL: "https://example.test/webhooks/telegram/bot/main",
            cutover.MAIN_SECRET: "fixture",
        }
        patched = cutover.updated_config(original, settings)
        self.assertEqual(patched, b"# original\r\nQA_BOT_TRANSPORT=webhook\r\nexport SAKURA_MAIN_TRANSPORT=webhook\r\n"
                                  b"LOCAL_FLAG=preserved\r\nTELEGRAM_WEBHOOK_PUBLIC_URL=https://example.test/webhooks/telegram/bot/main\r\n"
                                  b"TELEGRAM_WEBHOOK_SECRET=fixture\r\n")
        self.assertEqual(cutover.dotenv(patched)[cutover.TRANSPORT], "webhook")
        with self.assertRaises(cutover.CutoverError):
            cutover.updated_config(original + b"\r\nSAKURA_MAIN_TRANSPORT=mtproto\r\n", settings)

    def test_readiness_requires_the_live_original_receiver(self):
        self.assertTrue(cutover.Observation("mtproto", 86400, 1000, 375).ready)
        self.assertFalse(cutover.Observation("mtproto", 86399, 1000, 375).ready)
        self.assertFalse(cutover.Observation("mtproto", 86400, 30001, 375).ready)
        self.assertFalse(cutover.Observation("mtproto", -1, 1000, 0).ready)
        self.assertTrue(cutover.Observation("mtproto", 15, 1000, 0).ready)

    def test_compare_the_original_service_image_with_dependencies_present(self):
        compose = b'{"services":{"saas-cache":{"image":"redis"},"sakura-summary-bot":{"image":"local-bot"}}}'
        with patch.object(cutover, "compose", return_value=compose), \
                patch.object(cutover, "run", return_value=b"sha256:current\n") as run:
            cutover.require_image("sha256:current")
            run.assert_called_once_with("docker", "image", "inspect", "-f", "{{.Id}}", "local-bot")
            with self.assertRaisesRegex(cutover.CutoverError, "different image"):
                cutover.require_image("sha256:other")

    def test_running_snapshot_revision_matches_current_image_when_git_base_is_short(self):
        digest = "a" * 64
        container = {"Image": "sha256:" + "b" * 64, "Config": {"Labels": {
            "org.opencontainers.image.revision": "1234abcd",
            "org.sakura.source.sha256": digest,
            "com.docker.compose.config-hash": "fixture-hash",
        }}}
        with patch.object(cutover, "compose", return_value=f"{cutover.SERVICE} fixture-hash".encode()), \
                patch.object(cutover, "require_image") as require:
            self.assertEqual(cutover.image_and_compose(container), digest)
        require.assert_called_once_with(container["Image"])

    def test_revision_identity_rejects_malformed_explicit_source_label(self):
        for length in (40, 64):
            revision = "c" * length
            self.assertEqual(cutover.image_revision({"org.opencontainers.image.revision": revision}, "running"), revision)
            with self.assertRaisesRegex(cutover.CutoverError, "invalid source SHA-256"):
                cutover.image_revision({"org.opencontainers.image.revision": revision,
                                        "org.sakura.source.sha256": "d" * 40}, "running")

    def test_candidate_snapshot_revision_is_used_for_post_switch_verification(self):
        plan, candidate = self.plan(), self.candidate()
        digest = "c" * 64
        old = {"Id": plan.container["Image"], "Architecture": "amd64", "Os": "linux", "Config": {}}
        target = {**old, "Id": candidate.image_id, "Config": {"Labels": {
            "org.opencontainers.image.revision": "1234abcd",
            "org.sakura.source.sha256": digest,
        }}}
        with patch.dict(os.environ, {}, clear=True), \
                patch.object(cutover, "run", return_value=json.dumps([target, old]).encode()), \
                patch.object(cutover.Path, "is_file", return_value=True), \
                patch.object(cutover.Path, "is_symlink", return_value=False), \
                patch.object(cutover.Path, "read_bytes", return_value=candidate.original), \
                patch.object(cutover, "compose_config", side_effect=[self.compose_config("sakura-bot:original"),
                                                                     self.compose_config("sakura-bot:candidate")]):
            inspected = cutover.inspect_candidate(plan, "sakura-bot:candidate", candidate.image_id)
        self.assertEqual(inspected.revision, digest)
        self.assertEqual(inspected.image_id, candidate.image_id)

    def test_restore_rechecks_upstream_after_stopping_the_worker(self):
        plan = self.plan()
        with patch.object(cutover, "receiver", side_effect=[("", 0), (plan.main_url, 2)]), \
                patch.object(cutover.Path, "read_bytes", return_value=plan.replacement), \
                patch.object(cutover, "require_image"), patch.object(cutover, "compose") as compose, \
                patch.object(cutover, "queues_clear") as queues, patch.object(cutover, "replace_config") as replace, \
                patch.object(cutover, "recreate") as recreate:
            with self.assertRaisesRegex(cutover.CutoverError, "preserve pending delivery"):
                cutover.recover(plan)
        compose.assert_called_once_with("stop", "-t", "30", cutover.SERVICE, timeout=50)
        queues.assert_not_called()
        replace.assert_not_called()
        recreate.assert_called_once_with(plan, None)

    def test_restore_leaves_authoritative_queue_and_recreates_same_service(self):
        plan = self.plan()
        order = []
        with patch.object(cutover, "receiver", return_value=("", 0)), \
                patch.object(cutover.Path, "read_bytes", return_value=plan.replacement), \
                patch.object(cutover, "require_image"), \
                patch.object(cutover, "compose", side_effect=lambda *a, **k: order.append("stop")), \
                patch.object(cutover, "queues_clear", side_effect=lambda *a: order.append("queue") or True), \
                patch.object(cutover, "replace_config", side_effect=lambda *a: order.append(a)), \
                patch.object(cutover, "recreate", side_effect=lambda *a: order.append("recreate")), \
                patch.object(cutover, "wait_for_health"), patch.object(cutover, "wait_for_receivers") as verify:
            cutover.recover(plan)
        self.assertEqual(order, ["stop", "queue", (plan.replacement, plan.original, Path("data/.env")), "recreate"])
        verify.assert_called_once_with(plan, "mtproto")

    def test_candidate_is_pinned_and_only_changes_the_original_service_image(self):
        plan, candidate = self.plan(), self.candidate()
        old = {"Id": plan.container["Image"], "Architecture": "amd64", "Os": "linux",
               "Config": {"Env": ["EXISTING_FLAG=1"], "Cmd": ["sakura-main"]}}
        target = {**old, "Id": candidate.image_id,
                  "Config": {**old["Config"], "Labels": {"org.opencontainers.image.revision": candidate.revision}}}
        for change in (None, "dependency", "runtime", "id"):
            with self.subTest(change=change):
                proposed = self.compose_config("sakura-bot:candidate")
                test_target = target
                if change == "dependency":
                    proposed["services"]["saas-cache"]["image"] = "another-cache"
                if change == "runtime":
                    test_target = {**target, "Config": {**target["Config"], "Env": []}}
                if change == "id":
                    test_target = {**target, "Id": "sha256:" + "b" * 64}
                with patch.dict(os.environ, {}, clear=True), \
                        patch.object(cutover, "run", return_value=json.dumps([test_target, old]).encode()), \
                        patch.object(cutover.Path, "is_file", return_value=True), \
                        patch.object(cutover.Path, "is_symlink", return_value=False), \
                        patch.object(cutover.Path, "read_bytes", return_value=candidate.original), \
                        patch.object(cutover, "compose_config", side_effect=[self.compose_config("sakura-bot:original"), proposed]) as config:
                    if change:
                        with self.assertRaises(cutover.CutoverError):
                            cutover.inspect_candidate(plan, "sakura-bot:candidate", candidate.image_id)
                    else:
                        self.assertEqual(cutover.inspect_candidate(plan, "sakura-bot:candidate", candidate.image_id), candidate)
                        self.assertEqual(config.call_args.kwargs["env"][cutover.COMPOSE_IMAGE], "sakura-bot:candidate")

    def test_compose_comparison_preserves_paths_instead_of_resolving_live_env_files(self):
        config = self.compose_config("sakura-bot:original")
        config["services"][cutover.SERVICE]["env_file"] = [{"path": "data/.env", "required": True}]
        with patch.object(cutover, "compose", return_value=json.dumps(config).encode()) as compose:
            self.assertEqual(cutover.compose_config(), config)
        compose.assert_called_once_with("config", "--no-env-resolution", "--format", "json")

    def test_mysql_clients_use_the_selected_container_socket(self):
        with patch.dict(os.environ, {cutover.MYSQL_CONTAINER_ENV: ""}):
            self.assertEqual(cutover.mysql_command("mysql"), ("mysql",))
        with patch.dict(os.environ, {cutover.MYSQL_CONTAINER_ENV: "db-mysql"}):
            with patch.object(cutover, "run", return_value=b"58\n") as run:
                self.assertEqual(cutover.mysql("SELECT MAX(version) FROM schema_migrations", "sakura_bot"), "58")
            args = run.call_args.args
            self.assertEqual(args[:5], ("docker", "exec", "db-mysql", "sh", "-ec"))
            self.assertIn('exec "$program" --protocol=socket -uroot "$@"', args[5])
            self.assertEqual(args[6:12], ("sakura-mysql", "mysql", "-N", "-B", "sakura_bot", "-e"))
            self.assertEqual(cutover.mysql_command("mysqldump")[-1], "mysqldump")
        with patch.dict(os.environ, {cutover.MYSQL_CONTAINER_ENV: "--invalid"}):
            with self.assertRaises(cutover.CutoverError):
                cutover.mysql_command("mysql")

    def test_docker_database_requires_the_original_compose_files_and_network(self):
        files = [str(Path(name).resolve()) for name in ("docker-compose.yml", "deploy/compose.server.yml")]
        container = {
            "Config": {"Labels": {
                "com.docker.compose.project": "sakura-bot-go",
                "com.docker.compose.project.config_files": ",".join(files),
            }},
            "NetworkSettings": {"Networks": {"db-net": {}}},
        }
        database = {"Name": "/db-mysql", "State": {"Running": True}, "NetworkSettings": {"Networks": {"db-net": {}}}}
        env = {"MYSQL_HOST": "db-mysql"}
        shell = {
            cutover.MYSQL_CONTAINER_ENV: "db-mysql",
            "COMPOSE_PROJECT_NAME": "sakura-bot-go",
            "COMPOSE_PATH_SEPARATOR": os.pathsep,
            "COMPOSE_FILE": os.pathsep.join(files),
        }
        with patch.dict(os.environ, shell), patch.object(cutover, "run", return_value=json.dumps([database]).encode()) as run:
            cutover.verify_database_target(container, env)
            run.assert_called_once_with("docker", "inspect", "--type", "container", "db-mysql")
            with self.assertRaises(cutover.CutoverError):
                cutover.verify_database_target(container, {"MYSQL_HOST": "another-mysql"})
            with patch.dict(os.environ, {"COMPOSE_FILE": files[0]}):
                with self.assertRaises(cutover.CutoverError):
                    cutover.verify_database_target(container, env)
            with patch.object(cutover, "run", return_value=json.dumps([{**database, "NetworkSettings": {"Networks": {"another": {}}}}]).encode()):
                with self.assertRaises(cutover.CutoverError):
                    cutover.verify_database_target(container, env)

    def test_receiver_check_requires_a_live_qa_consumer(self):
        plan = self.plan()
        with patch.object(cutover, "receiver", side_effect=[(plan.main_url, 0), (plan.qa_url, 0)] * 2), \
                patch.object(cutover, "mysql", side_effect=["webhook", "0", "webhook", "1", "1"]) as mysql, \
                patch.object(cutover.time, "monotonic", side_effect=[0, 1, 2]), \
                patch.object(cutover.time, "sleep") as sleep:
            self.assertTrue(cutover.wait_for_receivers(plan, "webhook"))
        sleep.assert_called_once_with(2)
        for call in mysql.call_args_list[1::2]:
            self.assertIn("telegram_qa_consumers WHERE bot_id=456", call.args[0])
            self.assertIn("IS_USED_LOCK", call.args[0])
        self.assertIn("u.created_ms>=t.changed_ms", mysql.call_args.args[0])

    def test_webhook_confirmation_allows_a_provider_retry(self):
        plan = self.plan()
        with patch.object(cutover, "receiver", side_effect=[("", 7), (plan.main_url, 7), (plan.qa_url, 0)]), \
                patch.object(cutover, "mysql", side_effect=["webhook", "1", "1"]), \
                patch.object(cutover.time, "monotonic", side_effect=[0, 1, 65]), \
                patch.object(cutover.time, "sleep"):
            self.assertTrue(cutover.wait_for_receivers(plan, "webhook"))

    def test_registered_webhook_without_current_receipt_reports_unverified(self):
        plan = self.plan()
        with patch.object(cutover, "receiver", side_effect=[(plan.main_url, 0), (plan.qa_url, 0)]), \
                patch.object(cutover, "mysql", side_effect=["webhook", "1", "0"]), \
                patch.object(cutover.time, "monotonic", side_effect=[0, 1]), \
                patch.object(cutover.time, "sleep") as sleep, \
                patch("builtins.print") as display:
            self.assertFalse(cutover.wait_for_receivers(plan, "webhook"))
        sleep.assert_not_called()
        self.assertIn("main_delivery=awaiting_receipt", display.call_args.args[0])

    def test_candidate_configuration_write_rolls_back_a_partial_update(self):
        plan, candidate = self.plan(), self.candidate()
        data_env, compose_env = Path("data/.env"), Path(".env")
        files = {data_env: plan.original, compose_env: candidate.original}
        calls = []

        def write(before, after, path):
            self.assertEqual(files[path], before)
            files[path] = after
            calls.append(path)
            if path == compose_env and after == candidate.replacement:
                raise KeyboardInterrupt()

        with patch.object(cutover.Path, "is_file", return_value=True), \
                patch.object(cutover.Path, "is_symlink", return_value=False), \
                patch.object(cutover.Path, "read_bytes", lambda path: files[path]), \
                patch.object(cutover, "replace_config", side_effect=write):
            with self.assertRaises(KeyboardInterrupt):
                cutover.replace_configs(plan, candidate)
        self.assertEqual(files, {data_env: plan.original, compose_env: candidate.original})
        self.assertEqual(calls, [data_env, compose_env, compose_env, data_env])

    def test_candidate_backup_preserves_real_compose_env_and_served_index(self):
        plan, candidate = self.plan(), self.candidate()
        index = b"<html><script src=\"/assets/example.js\"></script></html>"

        def run(*args, **kwargs):
            if args[:2] == ("docker", "cp"):
                Path(args[-1], "index.html").write_bytes(index)
            elif args[0] == "timeout":
                self.assertEqual(args[-1], plan.database)
                output = args.index("sakura-backup") + 1
                self.assertEqual(args[output + 1], "mysqldump")
                self.assertIn("--hex-blob", args)
                Path(args[output]).write_bytes(b"backup fixture")

        with tempfile.TemporaryDirectory() as work, patch.object(cutover, "run", side_effect=run) as commands, \
                patch.object(cutover, "verify_webui") as verify:
            backup = Path(work)
            cutover.backup_candidate(plan, candidate, backup)
            self.assertEqual((backup / "compose.env").read_bytes(), candidate.original)
            self.assertEqual((backup / "database.sql.gz").read_bytes(), b"backup fixture")
            self.assertFalse((backup / "database.sql.gz.part").exists())
            verify.assert_called_once_with(plan.container, hashlib.sha256(index).hexdigest())
            commands.assert_any_call("gzip", "-t", str(backup / "database.sql.gz.part"), timeout=60)

    def test_candidate_is_restarted_when_a_review_rule_would_be_bypassed(self):
        plan, candidate = self.plan(), self.candidate()
        with patch.object(cutover, "receiver", return_value=("", 0)), \
                patch.object(cutover.Path, "read_bytes", side_effect=[plan.replacement, candidate.replacement]), \
                patch.object(cutover, "check_replacement"), patch.object(cutover, "compose"), \
                patch.object(cutover, "queues_clear", return_value=True), \
                patch.object(cutover, "reviewed_rules_clear", return_value=False), \
                patch.object(cutover, "replace_configs") as replace, patch.object(cutover, "recreate") as recreate:
            with self.assertRaisesRegex(cutover.CutoverError, "review rules"):
                cutover.recover(plan, candidate, Path("backup"))
        recreate.assert_called_once_with(plan, candidate)
        replace.assert_not_called()

    def test_candidate_rollback_restores_the_live_static_overlay(self):
        plan, candidate = self.plan(), self.candidate()
        restored = {"Id": "restored", "Image": plan.container["Image"]}
        index = b"existing deployed index"
        backup = Path("backup")
        with patch.object(cutover, "receiver", return_value=("", 0)), \
                patch.object(cutover.Path, "read_bytes", side_effect=[plan.replacement, candidate.replacement, index]), \
                patch.object(cutover, "check_replacement"), patch.object(cutover, "compose"), \
                patch.object(cutover, "compose_config", return_value=candidate.original_compose), \
                patch.object(cutover, "queues_clear", return_value=True), \
                patch.object(cutover, "reviewed_rules_clear", return_value=True), \
                patch.object(cutover, "replace_configs") as replace, patch.object(cutover, "recreate") as recreate, \
                patch.object(cutover, "wait_for_health", return_value=restored), \
                patch.object(cutover, "wait_for_receivers"), patch.object(cutover, "run") as commands, \
                patch.object(cutover, "verify_webui") as verify:
            cutover.recover(plan, candidate, backup)
        replace.assert_called_once_with(plan, candidate, restore=True)
        recreate.assert_called_once_with(plan, None)
        commands.assert_called_once_with("docker", "cp", str(backup / "webui") + "/.",
                                         "restored:/app/web/dist/", timeout=45)
        verify.assert_called_once_with(restored, hashlib.sha256(index).hexdigest())

    def test_candidate_check_verifies_image_while_receipt_window_is_pending(self):
        plan, candidate = self.plan(86399), self.candidate()
        with patch.object(sys, "argv", ["script", "--check", "--candidate-image", "sakura-bot:candidate",
                                        "--candidate-id", candidate.image_id, "settings.env"]), \
                patch.object(cutover.os, "umask"), patch.object(cutover, "private_settings", return_value={}), \
                patch.object(cutover, "inspect_plan", return_value=plan), \
                patch.object(cutover, "inspect_candidate", return_value=candidate) as inspect, \
                patch.object(cutover, "apply") as apply:
            self.assertEqual(cutover.main(), 2)
        inspect.assert_called_once_with(plan, "sakura-bot:candidate", candidate.image_id)
        apply.assert_not_called()

    def test_candidate_apply_recreates_only_the_original_service_with_the_pinned_image(self):
        plan, candidate = self.plan(), self.candidate()
        events = []
        fcntl = Mock(LOCK_EX=1, LOCK_NB=2)
        current = {"Id": "replacement", "Image": candidate.image_id}
        with tempfile.TemporaryDirectory() as work:
            cwd = Path.cwd()
            try:
                os.chdir(work)
                with patch.dict(sys.modules, {"fcntl": fcntl}), \
                        patch.object(cutover, "inspect_plan", return_value=plan), \
                        patch.object(cutover, "inspect_candidate", return_value=candidate), \
                        patch.object(cutover, "backup_candidate", side_effect=lambda *_: events.append("backup")), \
                        patch.object(cutover, "prepare", side_effect=lambda *_: events.append("prepare")), \
                        patch.object(cutover, "inspect_container", return_value=plan.container), \
                        patch.object(cutover, "image_and_compose", return_value=plan.revision), \
                        patch.object(cutover, "replace_configs", side_effect=lambda *args: events.append(args)), \
                        patch.object(cutover, "compose_config", return_value=candidate.replacement_compose), \
                        patch.object(cutover, "require_image", side_effect=lambda image: events.append(image)), \
                        patch.object(cutover, "compose", side_effect=lambda *args, **kwargs: events.append(args)), \
                        patch.object(cutover, "wait_for_health", return_value=current) as health, \
                        patch.object(cutover, "wait_for_receivers", return_value=True) as receivers, \
                        patch.object(cutover, "verify_webui") as verify:
                    self.assertEqual(cutover.apply({}, "sakura-bot:candidate", candidate.image_id), 0)
            finally:
                os.chdir(cwd)
        self.assertEqual(events, ["backup", "prepare", (plan, candidate), candidate.image_id, candidate.image_id,
                                  ("up", "-d", "--no-deps", "--force-recreate", "--no-build", "--pull", "never", cutover.SERVICE)])
        health.assert_called_once_with(plan, candidate)
        receivers.assert_called_once_with(plan, "webhook")
        verify.assert_called_once_with(current)

    @staticmethod
    def plan(observed=86400):
        return cutover.Plan({"Image": "sha256:fixture", "Id": "original", "State": {"StartedAt": "fixture-start"}},
                            "a" * 40, "sakura_bot", 123, "123:main",
                            "456:qa", "https://example.test/assistant", "https://example.test/main",
                            b"old", b"new", cutover.Observation("mtproto", observed, 1000, 20))

    @staticmethod
    def compose_config(image):
        return {"name": "sakura-bot-go", "services": {
            cutover.SERVICE: {"image": image, "ports": [{"published": "8081", "target": 8080}]},
            "saas-cache": {"image": "redis"},
        }}

    @classmethod
    def candidate(cls):
        return cutover.Candidate("sha256:" + "c" * 64, "d" * 40,
                                 b"COMPOSE_PROJECT_NAME=sakura-bot-go\nSAKURA_BOT_IMAGE=sakura-bot:original\n",
                                 b"COMPOSE_PROJECT_NAME=sakura-bot-go\nSAKURA_BOT_IMAGE=sakura-bot:candidate\n",
                                 cls.compose_config("sakura-bot:original"), cls.compose_config("sakura-bot:candidate"))
