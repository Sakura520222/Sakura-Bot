import importlib.util
from pathlib import Path
import sys
import unittest
from unittest.mock import patch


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
        recreate.assert_called_once_with(plan)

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
        self.assertEqual(order, ["stop", "queue", (plan.replacement, plan.original), "recreate"])
        verify.assert_called_once_with(plan, "mtproto")

    @staticmethod
    def plan():
        return cutover.Plan({"Image": "sha256:fixture"}, "a" * 40, "sakura_bot", 123, "123:main",
                            "456:qa", "https://example.test/assistant", "https://example.test/main",
                            b"old", b"new", cutover.Observation("mtproto", 86400, 1000, 0))
