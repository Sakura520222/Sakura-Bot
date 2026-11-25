import assert from "node:assert/strict";
import test from "node:test";
import { channelMonitorReference, findMonitoredChannel } from "../src/utils/monitoring-channels.ts";
import { getChannelName } from "../src/utils/formatters.ts";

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

test("a numeric monitoring reference displays its Telegram handle or an ID", () => {
  const reference = "https://t.me/c/2345761655";
  assert.equal(getChannelName(reference, "FireflyMC"), "@FireflyMC");
  assert.equal(getChannelName(reference), "ID 2345761655");
  assert.equal(getChannelName("https://t.me/-1002345761655"), "ID -1002345761655");
  assert.equal(getChannelName("https://t.me/FireflyMC"), "@FireflyMC");
});
