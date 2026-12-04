import assert from "node:assert/strict";
import { createHash, randomBytes } from "node:crypto";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import http from "node:http";
import https from "node:https";
import net from "node:net";
import os from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright-core";
import pg from "pg";
import {
  sourceSettings,
  feedRace,
  provenanceAndRetry,
  tokenLifecycle,
} from "./regressions.mjs";

const dsn = process.env.TEST_DATABASE_URL;
if (!dsn || !["127.0.0.1", "localhost"].includes(new URL(dsn).hostname))
  throw Error(
    "Set TEST_DATABASE_URL to a disposable local PostgreSQL database.",
  );

async function listen(server) {
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  return server.address().port;
}
const reserve = net.createServer();
const backendPort = await listen(reserve);
await new Promise((resolve) => reserve.close(resolve));
const temp = await mkdtemp(join(os.tmpdir(), "groundlog-browser-"));
const db = new pg.Client({ connectionString: dsn });
let app, proxy, browser, ownerID;
try {
  await db.connect();
  execFileSync(
    "openssl",
    [
      "req",
      "-x509",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-days",
      "1",
      "-subj",
      "/CN=localhost",
      "-keyout",
      join(temp, "key.pem"),
      "-out",
      join(temp, "cert.pem"),
    ],
    { stdio: "ignore" },
  );
  proxy = https.createServer(
    {
      key: await readFile(join(temp, "key.pem")),
      cert: await readFile(join(temp, "cert.pem")),
    },
    (incoming, response) => {
      const upstream = http.request(
        {
          hostname: "127.0.0.1",
          port: backendPort,
          path: incoming.url,
          method: incoming.method,
          headers: incoming.headers,
        },
        (reply) => {
          response.writeHead(reply.statusCode, reply.headers);
          reply.pipe(response);
        },
      );
      upstream.on("error", () => {
        response.writeHead(502);
        response.end();
      });
      incoming.pipe(upstream);
    },
  );
  const origin = "https://127.0.0.1:" + (await listen(proxy));
  app = spawn(
    process.env.GROUNDLOG_BINARY || resolve("../../groundlog-server"),
    [],
    {
      env: {
        ...process.env,
        PUBLIC_URL: origin,
        LISTEN: "127.0.0.1:" + backendPort,
        DATABASE_URL: dsn,
        GOOGLE_CLIENT_ID: "browser-fixture",
        GOOGLE_CLIENT_SECRET: "fixture",
        MASTODON_CLIENTS: JSON.stringify({
          "social.example": { id: "fixture", secret: "fixture" },
        }),
      },
      stdio: ["ignore", "ignore", "inherit"],
    },
  );
  app.on("error", console.error);
  const local = "http://127.0.0.1:" + backendPort;
  let ready = false;
  for (let n = 0; n < 75; n++) {
    if (
      await fetch(local)
        .then((r) => r.ok)
        .catch(() => false)
    ) {
      ready = true;
      break;
    }
    if (app.exitCode !== null) break;
    await delay(100);
  }
  assert(ready, "Go server did not start");
  const username = "browser_" + randomBytes(6).toString("hex");
  const session = randomBytes(32).toString("base64url");
  ownerID = (
    await db.query(
      "INSERT INTO accounts(issuer,subject,username) VALUES('browser-test',$1,$1) RETURNING id",
      [username],
    )
  ).rows[0].id;
  await db.query(
    "INSERT INTO credentials(digest,account_id,kind,name,expires_at) VALUES($1,$2,'session','Browser test',now()+interval '10 minutes')",
    [createHash("sha256").update(session).digest(), ownerID],
  );
  browser = await chromium.launch({
    executablePath: process.env.CHROME_BIN || "/usr/bin/google-chrome",
    headless: true,
  });
  const context = await browser.newContext({
    ignoreHTTPSErrors: true,
    viewport: { width: 390, height: 844 },
  });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  page.on("console", (e) => {
    if (e.text().includes("Content Security Policy")) errors.push(e.text());
  });
  page.setDefaultTimeout(7500);
  await page.goto(origin + "/settings");
  await page.getByRole("link", { name: "Continue with Google" }).waitFor();
  await page.getByRole("button", { name: "Continue with Mastodon" }).waitFor();
  await page.goto(origin + "/new");
  await page.getByRole("link", { name: "Continue to sign in" }).waitFor();
  await context.addCookies([
    {
      name: "__Host-groundlog",
      value: session,
      url: origin,
      secure: true,
      httpOnly: true,
      sameSite: "Lax",
    },
  ]);
  await page.goto(origin + "/settings");
  await sourceSettings(page, origin);
  await page.getByLabel("Device name").fill("Browser fixture");
  await page.getByRole("button", { name: "Create device token" }).click();
  const tokenText = await page.getByText(/^Copy this token now:/).textContent();
  const token = tokenText.match(/[A-Za-z0-9_-]{43}$/)[0];
  await page.goto(origin + "/new");
  await page.getByText("Posting as @" + username).waitFor();
  // Exercise the UI contract with a deterministic catalogue response.
  await page.route("**/v1/substances?**", (route) =>
    route.fulfill({ json: ["Example label"] }),
  );
  await page.getByLabel("Reported substance").fill("Exa");
  await page.waitForFunction(
    () =>
      document.querySelector("#suggestions option")?.textContent ===
      "Example label",
  );
  await page.getByLabel("Reported substance").fill("Example label");
  await page.getByLabel("Dose on label").fill("20 mg/tablet");
  await page.getByLabel("Brand").fill("Example brand");
  await page.getByLabel("Approximate location").fill("Park");
  const png = await page.evaluate(() => {
    const canvas = document.createElement("canvas");
    canvas.width = 32;
    canvas.height = 32;
    const ctx = canvas.getContext("2d");
    ctx.fillStyle = "#224430";
    ctx.fillRect(0, 0, 32, 32);
    return canvas.toDataURL("image/png").split(",")[1];
  });
  await page.locator("input[type=file]").setInputFiles({
    name: "label.png",
    mimeType: "image/png",
    buffer: Buffer.from(png, "base64"),
  });
  await page.waitForFunction(
    () => document.querySelector("#preview").naturalWidth > 0,
  );
  await page.getByRole("button", { name: "Publish" }).click();
  await page.waitForURL(/\/finds\/\d+$/);
  const entryURL = page.url();
  const entryID = new URL(entryURL).pathname.split("/").at(-1);
  const readSource = async () =>
    (
      await db.query("SELECT source FROM finds WHERE id=$1 AND account_id=$2", [
        entryID,
        ownerID,
      ])
    ).rows[0].source;
  assert.equal(await readSource(), "https://anodyne.wiki");
  await page.getByText("20 mg/tablet", { exact: true }).waitFor();
  await page.getByText("Example brand", { exact: true }).waitFor();
  await page.goto(origin);
  const card = page.locator(
    'a.tile[href="' + new URL(entryURL).pathname + '"]',
  );
  await card.waitFor();
  await card.click();
  await page.goto(origin + "/settings");
  await page.getByLabel("Anodyne base URL").fill("https://second.example");
  await page.getByRole("button", { name: "Save connection" }).click();
  await page.getByText("Connection settings saved.").waitFor();
  await page.goto(entryURL);
  await page.getByRole("link", { name: "Edit entry" }).click();
  await page.getByLabel("Brand").fill("Updated brand");
  await page.getByRole("button", { name: "Save changes" }).click();
  await page.waitForURL(entryURL);
  assert.equal(
    await readSource(),
    "https://anodyne.wiki",
    "An unchanged reported substance keeps its original source",
  );
  await page.getByRole("link", { name: "Edit entry" }).click();
  await page.getByRole("button", { name: "Use Unknown" }).click();
  await page.getByLabel("Remove current photograph").check();
  await page.getByRole("button", { name: "Save changes" }).click();
  await page.waitForURL(entryURL);
  await page.getByRole("heading", { name: "Unknown" }).waitFor();
  assert.equal(await page.locator(".full").count(), 0);
  assert.equal(await readSource(), "");
  await page.goto(origin + "/mine");
  await page
    .locator('a.tile[href="' + new URL(entryURL).pathname + '"]')
    .waitFor();
  await page.goto(origin + "/settings");
  await page.getByLabel("Username", { exact: true }).fill(username);
  await page.getByLabel("Device API token").fill(token);
  await page.getByRole("button", { name: "Verify and connect" }).click();
  await page.getByText("Connected as @" + username + " in this tab.").waitFor();
  await page.reload();
  await page.getByText("Connected as @" + username + " in this tab.").waitFor();
  const remoteRequests = [];
  await page.route("https://remote.example/**", async (route) => {
    remoteRequests.push(await route.request().allHeaders());
    await route.fulfill({
      json: [],
      headers: { "access-control-allow-origin": origin },
    });
  });
  await page.getByLabel("Finds API URL").fill("https://remote.example");
  await page.getByRole("button", { name: "Save connection" }).click();
  await page.getByText("Connection settings saved.").waitFor();
  assert.equal(
    await page.evaluate(() => sessionStorage.getItem("device")),
    null,
  );
  await page.goto(origin);
  await page.getByRole("heading", { name: "No finds here yet" }).waitFor();
  assert(remoteRequests.length > 0);
  assert(
    remoteRequests.every((h) => !h.authorization && !h.cookie),
    "Remote server received a previous credential",
  );
  await page.goto(origin + "/settings");
  await page.getByLabel("Finds API URL").fill(origin);
  await page.getByRole("button", { name: "Save connection" }).click();
  await page.getByText("Connection settings saved.").waitFor();
  await page.goto(entryURL);
  page.once("dialog", (dialog) => dialog.accept());
  await page.getByRole("button", { name: "Delete entry" }).click();
  await page.waitForURL(origin + "/mine");
  await page.getByRole("heading", { name: "No finds here yet" }).waitFor();
  await feedRace(page, origin);
  await provenanceAndRetry(page, origin, db, ownerID);
  await tokenLifecycle(page, origin, username, token);
  assert.deepEqual(errors, []);
  console.log(
    "Chromium passed sign-in UI, token issuance and scope, create, photo preview, gallery, edit and delete. Audit regressions passed for source attribution, filter races, form retries and credential cleanup.",
  );
} finally {
  if (browser) await browser.close();
  if (app && app.exitCode === null) app.kill("SIGTERM");
  if (proxy) {
    proxy.closeAllConnections();
    await new Promise((resolve) => proxy.close(resolve));
  }
  if (ownerID) await db.query("DELETE FROM accounts WHERE id=$1", [ownerID]);
  await db.end();
  await rm(temp, { recursive: true, force: true });
}
