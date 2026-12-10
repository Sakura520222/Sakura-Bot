import hashlib
import importlib.util
import json
import os
from dataclasses import replace
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch


spec = importlib.util.spec_from_file_location("original_main_webhook", Path(__file__).with_name("original-main-webhook.py"))
cutover = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = cutover
spec.loader.exec_module(cutover)

PRIVATE_WEBHOOK_SETTINGS = (
    b"SAKURA_MAIN_TRANSPORT=webhook\n"
    b"TELEGRAM_WEBHOOK_PUBLIC_URL=https://example.test/webhooks/telegram/bot/main\n"
    b"TELEGRAM_WEBHOOK_SECRET=fixture-webhook-secret-0123456789abcdef\n"
)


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

    @unittest.skipUnless(os.name == "posix", "private cutover settings use POSIX file modes")
    def test_private_webhook_settings_keep_required_keys_and_reject_unsafe_proxies(self):
        with tempfile.TemporaryDirectory() as work:
            settings_file = Path(work, "settings.env")
            settings_file.write_bytes(PRIVATE_WEBHOOK_SETTINGS)
            settings_file.chmod(0o600)
            settings = cutover.private_settings(settings_file)
            self.assertEqual(settings, cutover.dotenv(PRIVATE_WEBHOOK_SETTINGS))
            self.assertEqual(set(settings), cutover.SETTINGS)

            for invalid in ("", "not-an-ip", "127.0.0.1,", "0.0.0.0/0", "127.0.0.1,::/0", "fe80::1%eth0"):
                with self.subTest(trusted_proxies=invalid):
                    settings_file.write_bytes(PRIVATE_WEBHOOK_SETTINGS + f"TRUSTED_PROXIES={invalid}\n".encode())
                    with self.assertRaisesRegex(cutover.CutoverError, "TRUSTED_PROXIES"):
                        cutover.private_settings(settings_file)

            settings_file.write_bytes(PRIVATE_WEBHOOK_SETTINGS + b"QA_BOT_TRANSPORT=webhook\n")
            with self.assertRaises(cutover.CutoverError):
                cutover.private_settings(settings_file)

    @unittest.skipUnless(os.name == "posix", "atomic cutover replacement preserves POSIX ownership and mode")
    def test_private_webhook_settings_atomically_replace_existing_trusted_proxies(self):
        with tempfile.TemporaryDirectory() as work:
            settings_file = Path(work, "settings.env")
            settings_file.write_bytes(PRIVATE_WEBHOOK_SETTINGS + b"TRUSTED_PROXIES=127.0.0.1, ::1/128, 192.168.32.1, 127.0.0.1/32\n")
            settings_file.chmod(0o600)
            settings = cutover.private_settings(settings_file)
            normalized = "127.0.0.1/32,::1/128,192.168.32.1/32"
            self.assertEqual(settings[cutover.TRUSTED_PROXIES], normalized)

            destination = Path(work, "data.env")
            original = (b"# original proxy\r\nexport TRUSTED_PROXIES='192.0.2.10'\r\nQA_BOT_TRANSPORT=webhook\r\n"
                        + PRIVATE_WEBHOOK_SETTINGS.replace(b"\n", b"\r\n") + b"LOCAL_FLAG=preserved")
            destination.write_bytes(original)
            destination.chmod(0o600)
            self.assertEqual(cutover.updated_config(original, cutover.dotenv(PRIVATE_WEBHOOK_SETTINGS)), original)
            expected = original.replace(b"'192.0.2.10'", normalized.encode())
            replacement = cutover.updated_config(original, settings)
            real_replace = os.replace

            def expect_atomic_replace(scratch, target):
                self.assertEqual(target, destination)
                self.assertEqual(Path(scratch).parent, destination.parent)
                self.assertEqual(destination.read_bytes(), original)
                self.assertEqual(Path(scratch).read_bytes(), expected)
                real_replace(scratch, target)

            with patch.object(cutover.os, "replace", side_effect=expect_atomic_replace) as install:
                cutover.replace_config(original, replacement, destination)
                install.assert_called_once()
            self.assertEqual(destination.read_bytes(), expected)
            self.assertEqual(destination.stat().st_mode & 0o777, 0o600)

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

    def test_webhook_processing_reports_a_bounded_epoch_sample(self):
        plan = self.plan()
        rows = (
            "pending\tnot_recorded\t4\n"
            "dispatching\tworking\t1\n"
            "delivered\tdone\t3\n"
            "delivered\tpending\t2\n"
            "delivered\tsending\t1\n"
            "delivered\tfailed\t2\n"
            "delivered\trejected\t1\n"
            "delivered\tinvalid\t1\n"
            "delivered\texpired\t1\n"
            "discarded\tignored\t2\n"
            "ignored\tnot_recorded\t1\n"
            "uncertain\tunknown\t1"
        )
        with patch.object(cutover, "mysql", return_value=rows) as mysql, patch("builtins.print") as display:
            cutover.report_webhook_processing(plan)
        mysql.assert_called_once()
        sql, database = mysql.call_args.args
        self.assertEqual(database, plan.database)
        normalized = "".join(sql.lower().split())
        for condition in (
            f"t.bot_id={plan.bot}", "t.mode='webhook'", "u.created_ms>=t.changed_ms", "orderbyu.update_iddesclimit100",
            "leftjointelegram_webhook_inboxi", "i.account_id='main'", "i.bot_id=o.bot_id",
            "i.update_id=o.update_id", "i.created_at>=o.changed_ms", "coalesce(i.status,'not_recorded')",
        ):
            self.assertIn(condition, normalized)
        for private_column in ("body", "payload", "chat_id"):
            self.assertNotIn(private_column, normalized)
        display.assert_called_once()
        label, _, data = display.call_args.args[0].partition("=")
        self.assertEqual(label, "main_processing_sample")
        self.assertEqual(json.loads(data), {
            "sampled": 20,
            "original": {"pending": 4, "dispatching": 1, "delivered": 11, "discarded": 2, "ignored": 1, "uncertain": 1},
            "managed": {"not_recorded": 5, "working": 1, "done": 3, "pending": 2, "sending": 1, "failed": 2,
                        "rejected": 1, "invalid": 1, "expired": 1, "ignored": 2, "unknown": 1},
        })

    def test_webhook_processing_reports_an_empty_epoch_sample(self):
        with patch.object(cutover, "mysql", return_value="") as mysql, patch("builtins.print") as display:
            cutover.report_webhook_processing(self.plan())
        mysql.assert_called_once()
        display.assert_called_once()
        label, _, data = display.call_args.args[0].partition("=")
        self.assertEqual(label, "main_processing_sample")
        self.assertEqual(json.loads(data), {
            "sampled": 0, "original": {}, "managed": {},
        })

    def test_webhook_processing_reports_unavailable_for_bad_data_or_query_failure(self):
        plan = self.plan()
        for invalid in (
            "pending\tnot_recorded", "pending\tnot_recorded\tnot-a-count", "pending\tnot_recorded\t-1",
            "pending\tnot_recorded\t0", "pending\tnot_recorded\t101", "bad-original\tdone\t1", "delivered\tbad-managed\t1",
        ):
            with self.subTest(raw=invalid), patch.object(cutover, "mysql", return_value=invalid) as mysql, \
                    patch("builtins.print") as display:
                cutover.report_webhook_processing(plan)
                mysql.assert_called_once()
                display.assert_called_once()
                self.assertEqual(display.call_args.args, ("main_processing_sample=unavailable",))
        with patch.object(cutover, "mysql", side_effect=cutover.CutoverError("private database failure")) as mysql, \
                patch("builtins.print") as display:
            cutover.report_webhook_processing(plan)
            mysql.assert_called_once()
            display.assert_called_once()
            self.assertEqual(display.call_args.args, ("main_processing_sample=unavailable",))

    def test_active_webhook_check_reports_processing_without_changing_receipt_status(self):
        plan = replace(self.plan(), observation=cutover.Observation("webhook", 0, 10, 0))
        for received, status in ((True, 0), (False, 2)):
            with self.subTest(received=received), patch.object(sys, "argv", ["script", "--check", "settings.env"]), \
                    patch.object(cutover.os, "umask"), patch.object(cutover, "private_settings", return_value={}), \
                    patch.object(cutover, "inspect_plan", return_value=plan), \
                    patch.object(cutover, "webhook_delivery_received", return_value=received), \
                    patch.object(cutover, "report_webhook_processing") as processing, \
                    patch("builtins.print") as display:
                self.assertEqual(cutover.main(), status)
                processing.assert_called_once_with(plan)
                marker = "received" if received else "awaiting_receipt"
                self.assertIn(f"main_delivery={marker}", display.call_args.args[0])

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
                        patch.object(cutover, "report_webhook_processing") as processing, \
                        patch.object(cutover, "verify_webui") as verify:
                    self.assertEqual(cutover.apply({}, "sakura-bot:candidate", candidate.image_id), 0)
            finally:
                os.chdir(cwd)
        self.assertEqual(events, ["backup", "prepare", (plan, candidate), candidate.image_id, candidate.image_id,
                                  ("up", "-d", "--no-deps", "--force-recreate", "--no-build", "--pull", "never", cutover.SERVICE)])
        health.assert_called_once_with(plan, candidate)
        receivers.assert_called_once_with(plan, "webhook")
        processing.assert_called_once_with(plan)
        verify.assert_called_once_with(current)

    def test_application_upgrade_rejects_a_different_source_schema(self):
        plan = self.plan()
        plan = replace(plan, observation=replace(plan.observation, mode="webhook"))
        with patch.object(cutover, "require_no_host_update"), \
                patch.object(cutover, "inspect_plan", return_value=plan), \
                patch.object(cutover, "application_schema", return_value=83), \
                patch.object(cutover, "inspect_candidate") as candidate:
            with self.assertRaisesRegex(cutover.CutoverError, "rehearsed source"):
                cutover.inspect_application_upgrade({}, "sakura-bot:candidate", "unused", plan.container["Image"], 82)
        candidate.assert_not_called()

    @unittest.skipUnless(os.name == "posix", "application upgrade uses POSIX locking and file ownership")
    def test_application_upgrade_changes_only_the_image_and_rolls_back_on_failed_health(self):
        plan, candidate = self.plan(), self.candidate()
        plan = replace(plan, observation=replace(plan.observation, mode="webhook"))
        current = {"Id": "replacement", "State": {"StartedAt": "2026-12-10T09:00:00.123Z"}}

        def backup(_, __, path):
            (path / "webui").mkdir()
            (path / "webui" / "index.html").write_bytes(b"old index")

        for failed in (False, True):
            with self.subTest(candidate_health_failed=failed), tempfile.TemporaryDirectory() as work:
                cwd = Path.cwd()
                try:
                    os.chdir(work)
                    Path("data").mkdir()
                    Path("data/.env").write_bytes(plan.original)
                    Path(".env").write_bytes(candidate.original)
                    fcntl = Mock(LOCK_EX=1, LOCK_NB=2)
                    startup = [cutover.CutoverError("candidate unavailable"), current] if failed else [current]
                    with patch.dict(sys.modules, {"fcntl": fcntl}), \
                            patch.object(cutover, "inspect_application_upgrade", return_value=(plan, candidate)), \
                            patch.object(cutover, "backup_candidate", side_effect=backup), \
                            patch.object(cutover, "require_no_host_update"), \
                            patch.object(cutover, "check_replacement"), \
                            patch.object(cutover, "recreate") as recreate, \
                            patch.object(cutover, "wait_for_health", side_effect=startup), \
                            patch.object(cutover, "application_schema", return_value=87), \
                            patch.object(cutover, "compose_config", return_value=candidate.original_compose), \
                            patch.object(cutover, "verify_webui"), \
                            patch.object(cutover, "wait_for_receivers", return_value=False) as receivers, \
                            patch.object(cutover, "prepare") as prepare, \
                            patch.object(cutover, "recover") as recover:
                        args = ({}, "sakura-bot:candidate", candidate.image_id, plan.container["Image"], 82, 87)
                        if failed:
                            with self.assertRaisesRegex(cutover.CutoverError, "candidate unavailable"):
                                cutover.application_upgrade(*args, check_only=False)
                        else:
                            self.assertEqual(cutover.application_upgrade(*args, check_only=False), 0)
                        self.assertEqual(Path(".env").read_bytes(), candidate.original if failed else candidate.replacement)
                        self.assertEqual(Path("data/.env").read_bytes(), plan.original)
                        self.assertEqual(recreate.call_count, 2 if failed else 1)
                        self.assertEqual(recreate.call_args.args, (plan,) if failed else (plan, candidate))
                        receivers.assert_called_once_with(plan, "webhook", receipt_after_ms=cutover.container_started_ms(current))
                        prepare.assert_not_called()
                        recover.assert_not_called()
                finally:
                    os.chdir(cwd)

    def test_application_receipt_ignores_updates_before_container_start(self):
        plan = self.plan()
        with patch.object(cutover, "mysql", return_value="0") as database:
            self.assertFalse(cutover.webhook_delivery_received(plan, 1786250000123))
        query = database.call_args.args[0]
        self.assertIn("u.created_ms>=t.changed_ms", query)
        self.assertIn("u.created_ms>1786250000123", query)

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
