import assert from "node:assert/strict";

// A missing expected request should fail the test, even when the network is idle.
async function within(promise) {
  let timer;
  try {
    return await Promise.race([
      promise,
      new Promise((_, reject) => {
        timer = setTimeout(
          () => reject(Error("Timed out waiting for fixture request")),
          8000,
        );
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}
const primary = (page) => page.locator("#find-form .primary");
const publish = async (page) => {
  await primary(page).click();
  await page.waitForURL(/\/finds\/\d+$/);
  return new URL(page.url()).pathname.split("/").at(-1);
};

export async function sourceSettings(page, origin) {
  await page.goto(origin + "/settings");
  const source = page.getByLabel("Anodyne base URL");
  const save = page.getByRole("button", { name: "Save connection" });
  assert.equal(await source.getAttribute("maxlength"), "240");
  await source.fill("https://anodyne.example:8443/path");
  await save.click();
  await page.getByRole("status").filter({ hasText: "port 443" }).waitFor();
  assert.equal(await page.evaluate(() => localStorage.getItem("source")), null);
  await source.evaluate((input) => {
    input.value = "https://anodyne.example/" + "a".repeat(240);
  });
  await save.click();
  assert.equal(await page.evaluate(() => localStorage.getItem("source")), null);
  await source.fill("https://anodyne.wiki:443");
  await page.getByLabel("Finds API URL").fill("https://finds.example:8443");
  await save.click();
  await page.getByText("Connection settings saved.").waitFor();
  assert.deepEqual(
    await page.evaluate(() => [localStorage.server, localStorage.source]),
    ["https://finds.example:8443", "https://anodyne.wiki"],
  );
  await page.getByLabel("Finds API URL").fill(origin);
  await save.click();
  await page.waitForFunction(
    (origin) => localStorage.server === origin,
    origin,
  );
}

export async function feedRace(page, origin) {
  const pattern = /\/v1\/finds\?/;
  const old = Promise.withResolvers(),
    fresh = Promise.withResolvers(),
    requested = Promise.withResolvers();
  function entries(count, label) {
    return Array.from({ length: count }, (_, n) => ({
      id: 100 - n,
      substance: label + n,
      hasPhoto: false,
      username: "fixture",
      createdAt: "2026-01-01T00:00:00Z",
    }));
  }
  await page.route(pattern, async (route) => {
    const params = new URL(route.request().url()).searchParams;
    if (params.has("before")) {
      requested.resolve();
      await old.promise;
      await route.fulfill({ json: entries(1, "Stale entry") });
    } else if (params.get("photos") === "0") {
      await fresh.promise;
      await route.fulfill({ json: entries(1, "Current entry") });
    } else await route.fulfill({ json: entries(25, "First page") });
  });
  try {
    await page.goto(origin);
    await page.getByRole("button", { name: "Load more" }).click();
    await within(requested.promise);
    await page.getByRole("button", { name: "All entries" }).click();
    assert.equal(
      await page.getByRole("button", { name: "Load more" }).isVisible(),
      false,
    );
    assert.equal(
      await page
        .getByRole("button", { name: "All entries" })
        .getAttribute("aria-pressed"),
      "true",
    );
    fresh.resolve();
    await page.getByText("Current entry0", { exact: true }).waitFor();
    old.resolve();
  } finally {
    fresh.resolve();
    old.resolve();
    await page.unrouteAll({ behavior: "wait" });
  }
  assert.deepEqual(await page.locator("#grid .title").allTextContents(), [
    "Current entry0",
  ]);
}

export async function provenanceAndRetry(page, origin, db, ownerID) {
  const ids = [];
  const path = origin + "/v1/finds";
  const article = (id) => origin + "/finds/" + id;
  let loseFirst = true;
  await page.route(path, async (route) => {
    if (route.request().method() !== "POST") return route.continue();
    ids.push(route.request().postDataJSON().requestId);
    const response = await route.fetch();
    assert(response.ok(), "Submission failed at the server");
    if (loseFirst) {
      loseFirst = false;
      return route.fulfill({
        status: 503,
        json: { error: "Test interrupted receipt" },
      });
    }
    await route.fulfill({ response });
  });
  const result = async (id) =>
    (
      await db.query(
        "SELECT source,substance FROM finds WHERE id=$1 AND account_id=$2",
        [id, ownerID],
      )
    ).rows[0];
  try {
    await page.goto(origin + "/new");
    await page.getByLabel("Reported substance").fill("Manual package");
    await primary(page).click();
    await page.getByText("Test interrupted receipt").waitFor();
    await page.evaluate(() =>
      window.dispatchEvent(
        new PageTransitionEvent("pageshow", { persisted: true }),
      ),
    );
    const first = await publish(page);
    assert.equal(ids.length, 2);
    assert.equal(
      ids[0],
      ids[1],
      "The retry should reuse the key when the server already received the upload",
    );
    assert.deepEqual(await result(first), {
      source: "",
      substance: "Manual package",
    });
    await page.goBack();
    await page.waitForURL(origin + "/new");
    await page.evaluate(() =>
      window.dispatchEvent(
        new PageTransitionEvent("pageshow", { persisted: true }),
      ),
    );
    await page.getByRole("button", { name: "Use Unknown" }).click();
    const second = await publish(page);
    assert.notEqual(first, second);
    assert.notEqual(ids.at(-1), ids[0]);
    assert.deepEqual(await result(second), {
      source: "",
      substance: "Unknown",
    });

    const hold = Promise.withResolvers(),
      seen = Promise.withResolvers();
    const editApi = path + "/" + first;
    await page.route(editApi, async (route) => {
      seen.resolve();
      await hold.promise;
      await route.continue();
    });
    try {
      await page.goto(origin + "/new?edit=" + first);
      await within(seen.promise);
      assert.equal(await page.locator("#find-form").isVisible(), false);
    } finally {
      hold.resolve();
    }
    await page.getByRole("button", { name: "Save changes" }).waitFor();
    assert.equal(
      await page.getByLabel("Reported substance").inputValue(),
      "Manual package",
    );
    await page.unroute(editApi);
    await page.goto(origin + "/new?edit=0");
    await page.getByText("Invalid find ID.").waitFor();
    assert.equal(await page.locator("#find-form").isVisible(), false);
    await page.goto(article(first));
  } finally {
    await page.unroute(path);
  }
}

export async function tokenLifecycle(page, origin, username, token) {
  await page.goto(origin + "/settings");
  const connect = async (key) => {
    await page.getByLabel("Username", { exact: true }).fill(username);
    await page.getByLabel("Device API token").fill(key);
    await page.getByRole("button", { name: "Verify and connect" }).click();
    await page
      .getByText("Connected as @" + username + " in this tab.")
      .waitFor();
  };
  await connect(token);
  const pattern = origin + "/account/tokens",
    gate = Promise.withResolvers(),
    seen = Promise.withResolvers();
  let posts = 0;
  await page.route(pattern, async (route) => {
    if (route.request().method() === "POST") {
      posts++;
      seen.resolve();
      await gate.promise;
    }
    await route.continue();
  });
  await page.getByLabel("Device name").fill("Second device");
  const createButton = page.getByRole("button", {
    name: "Create device token",
  });
  try {
    await createButton.evaluate((button) => {
      button.form.requestSubmit();
      button.form.requestSubmit();
    });
    await within(seen.promise);
    assert.equal(await createButton.isDisabled(), true);
  } finally {
    gate.resolve();
  }
  const second = await page.getByText(/^Copy this token now:/).textContent();
  assert.equal(posts, 1);
  await page.unroute(pattern);
  assert.notEqual(second.match(/[A-Za-z0-9_-]{43}$/)[0], token);
  const revoke = (name) =>
    page
      .locator("#account p")
      .filter({ hasText: name })
      .getByRole("button", { name: "Revoke" })
      .click();
  await revoke("Second device");
  await page
    .locator("#account p")
    .filter({ hasText: "Second device" })
    .waitFor({ state: "detached" });
  assert.equal(
    await page.evaluate(
      () => JSON.parse(sessionStorage.getItem("device")).token,
    ),
    token,
  );
  await revoke("Browser fixture");
  await page.waitForFunction(() => sessionStorage.getItem("device") === null);
  await page
    .getByRole("button", { name: "Clear saved token" })
    .waitFor({ state: "hidden" });

  await page.getByLabel("Device name").fill("Last device");
  await createButton.click();
  const last = await page.getByText(/^Copy this token now:/).textContent();
  await connect(last.match(/[A-Za-z0-9_-]{43}$/)[0]);
  page.once("dialog", (dialog) => dialog.accept());
  await page.getByRole("button", { name: "Delete account" }).click();
  await page.getByRole("link", { name: "Continue with Google" }).waitFor();
  assert.equal(
    await page.evaluate(() => sessionStorage.getItem("device")),
    null,
  );
}
