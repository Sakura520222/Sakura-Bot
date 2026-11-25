import assert from "node:assert/strict";
import test from "node:test";
import { channelMonitorReference, findMonitoredChannel } from "../src/utils/monitoring-channels.ts";

const chatID = -1001234567890;

test("a joined channel uses a public URL or a resolvable private channel reference", () => {
  assert.equal(channelMonitorReference({ chatID, username: "@MyNews" }), "https://t.me/MyNews");
  assert.equal(channelMonitorReference({ chatID }), "https://t.me/c/1234567890");
});

test("telegram IDs and username variants find the existing monitoring entry", () => {
  for (const url of [
    "https://t.me/c/1234567890/42",
    "-1001234567890",
    "1234567890",
    "@MyNews",
    "https://telegram.me/s/MYNEWS/",
  ]) {
    const monitored = { url, has_schedule: true };
    assert.equal(findMonitoredChannel([monitored], { chatID, username: "mynews" }), monitored);
  }
  assert.equal(findMonitoredChannel([{ url: "https://t.me/c/1234567891" }], { chatID }), undefined);
});
