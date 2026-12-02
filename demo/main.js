import { execFileSync } from "node:child_process";

import ffmpeg from "ffmpeg-static";
import { chromium } from "playwright";

// 定数
const URL = "http://localhost:8080";
const USERNAME = "utakata";
const PASSWORD = "cVK,6oS!*s~$|M-Wbp1_";
const INTERMEDIATE_OUTPUT = "video.webm";
const FINAL_OUTPUT = "video.webp";

function toLocalDateTimeString(date) {
  return new Date(
    date.getTime() - date.getTimezoneOffset() * 60000
  ).toISOString().slice(0, 16);
}

const browser = await chromium.launch();

const page = await browser.newPage({
  locale: "ja-JP",
  timezoneId: "Asia/Tokyo",
  viewport: {
    width: 1024,
    height: 640,
  },
});

await page.goto(URL);

// 録画開始
await page.screencast.start({ path: INTERMEDIATE_OUTPUT, fps: 15 });

// 操作シナリオ
await page.waitForTimeout(1000);

await page.getByLabel("ID").pressSequentially(USERNAME, { delay: 80 });

await page.waitForTimeout(1000);

await page.getByLabel("パスワード").fill(PASSWORD);
await page.waitForTimeout(2000);

await page.getByRole("button", { name: "ログイン" }).click();
await page.waitForTimeout(2000);

await page.getByLabel("ファイル").setInputFiles({
  name: "Example.pdf",
  mimeType: "application/pdf",
  buffer: Buffer.alloc(1024 ** 2)
});
await page.waitForTimeout(1000);

const date = new Date();
date.setDate(date.getDate() + 3);
await page.getByLabel("有効期限").fill(toLocalDateTimeString(date));
await page.waitForTimeout(1000);

await page.getByRole("button", { name: "共有" }).click();
await page.waitForTimeout(2000);

// 録画終了
await page.screencast.stop();

await browser.close();

// 最終出力
execFileSync(ffmpeg, [
  "-y",
  "-i", INTERMEDIATE_OUTPUT,
  "-c:v", "libwebp_anim",
  "-quality", "40",
  "-compression_level", "6",
  "-loop", "0",
  "-an",
  FINAL_OUTPUT,
]);
