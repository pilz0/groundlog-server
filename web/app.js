"use strict";
const $ = (id) => document.getElementById(id);
const node = (tag, text) => {
  const n = document.createElement(tag);
  if (text != null) n.textContent = text;
  return n;
};
const statusMessage = (text) => {
  $("status").textContent = text;
  $("status").hidden = !text;
};
const run =
  (fn) =>
  (...args) =>
    Promise.resolve()
      .then(() => fn(...args))
      .catch((e) => statusMessage(e.message));
const button = (text, fn) => {
  const b = node("button", text);
  b.type = "button";
  b.onclick = run(fn);
  return b;
};
const link = (text, url) => {
  const a = node("a", text);
  a.href = url;
  return a;
};
function endpointURL(value) {
  const url = new URL(value);
  if (
    (url.protocol !== "https:" && url.origin !== location.origin) ||
    url.username ||
    url.password ||
    url.href.includes("?") ||
    url.href.includes("#")
  ) {
    throw Error(
      "Enter an HTTPS base URL without a username, query or fragment.",
    );
  }
  return url.href.replace(/\/+$/, "");
}
function catalogueURL(value) {
  const base = endpointURL(value);
  const url = new URL(base);
  if (
    value.length > 240 ||
    base.length > 240 ||
    url.protocol !== "https:" ||
    url.port
  ) {
    throw Error(
      "Enter an HTTPS catalogue URL on port 443, up to 240 characters.",
    );
  }
  return base;
}
function savedURL(key, fallback, validate) {
  const saved = localStorage.getItem(key);
  if (!saved) return fallback;
  try {
    return validate(saved);
  } catch {
    localStorage.removeItem(key);
    return fallback;
  }
}
const config = {
  server: savedURL("server", location.origin, endpointURL),
  source: savedURL("source", "https://anodyne.wiki", catalogueURL),
};
function tabDevice() {
  const raw = sessionStorage.getItem("device");
  if (!raw) return null;
  try {
    const saved = JSON.parse(raw);
    if (
      saved?.server === config.server &&
      /^[a-z0-9_]{3,30}$/.test(saved.username || "") &&
      /^[A-Za-z0-9_-]{43}$/.test(saved.token || "")
    )
      return saved;
  } catch {
    /* Discard malformed entries from earlier browser sessions. */
  }
  sessionStorage.removeItem("device");
  return null;
}
async function request(base, path, method, body, device, signal) {
  const headers = {};
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (device) {
    if (device.server !== base)
      throw Error("Connect to this server in Settings.");
    headers.Authorization =
      "Basic " + btoa(device.username + ":" + device.token);
  }
  const res = await fetch(base + path, {
    method,
    signal,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
    credentials: base === location.origin && !device ? "same-origin" : "omit",
    redirect: "error",
  });
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    const error = Error(data.error || "Request failed (" + res.status + ").");
    error.status = res.status;
    throw error;
  }
  return res.status === 204 ? null : res.json();
}
function api(path, method = "GET", body, account = false, signal) {
  return request(
    account ? location.origin : config.server,
    path,
    method,
    body,
    account ? null : tabDevice(),
    signal,
  );
}
function signInNotice(target) {
  const remote = config.server !== location.origin;
  const panel = node("div");
  panel.className = "notice";
  panel.append(
    node("h2", "Sign in to your journal"),
    node(
      "p",
      remote
        ? "Connect a device token for " + new URL(config.server).host + "."
        : "Sign in to log finds and manage your entries.",
    ),
    link(
      remote ? "Connect a device" : "Continue to sign in",
      remote ? "/settings#device" : "/settings#account-section",
    ),
  );
  target.replaceChildren(panel);
}
const fmtDate = (s) =>
  new Date(s).toLocaleDateString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
  });
let before = 0,
  photos = true,
  activeFeed = null;
const mine = location.pathname === "/mine";
function photoURL(id) {
  return config.server + "/v1/finds/" + id + "/photo";
}
async function feed(reset) {
  if (!reset && activeFeed) return;
  activeFeed?.abort();
  const controller = new AbortController();
  activeFeed = controller;
  try {
    if (reset) {
      before = 0;
      $("grid").replaceChildren();
      $("empty").hidden = true;
      $("more").hidden = true;
      statusMessage("");
    }
    const rows = await api(
      "/v1/finds?" +
        new URLSearchParams({
          photos: photos ? "1" : "0",
          mine: mine ? "1" : "0",
          ...(before ? { before } : {}),
        }),
      "GET",
      undefined,
      false,
      controller.signal,
    );
    if (controller.signal.aborted) return;
    for (const f of rows) {
      const a = link("", "/finds/" + f.id);
      a.className = "tile";
      if (f.hasPhoto) {
        const img = node("img");
        img.referrerPolicy = "no-referrer";
        img.src = photoURL(f.id);
        img.alt = f.substance + " find";
        img.loading = "lazy";
        a.append(img);
      }
      const d = node("div"),
        t = node("span", f.substance);
      t.className = "title";
      d.append(
        t,
        node("small", "@" + f.username + " · " + fmtDate(f.createdAt)),
      );
      a.append(d);
      $("grid").append(a);
    }
    if (rows.length) before = rows.at(-1).id;
    $("empty").hidden = $("grid").children.length > 0;
    $("more").hidden = rows.length < 25;
  } catch (error) {
    if (controller.signal.aborted) return;
    if (mine && error.status === 401) signInNotice($("grid"));
    else throw error;
  } finally {
    if (activeFeed === controller) activeFeed = null;
  }
}
function filters(v) {
  photos = v;
  $("pictures").setAttribute("aria-pressed", v);
  $("all").setAttribute("aria-pressed", !v);
  return feed(true);
}
async function detail(id) {
  const f = await api("/v1/finds/" + id);
  const el = $("entry");
  document.title = f.substance + " · Groundlog";
  el.replaceChildren(
    node("h1", f.substance),
    node("p", "Logged by @" + f.username + " · " + fmtDate(f.createdAt)),
  );
  if (f.hasPhoto) {
    const img = node("img");
    img.className = "full";
    img.alt = f.substance + " photograph";
    img.referrerPolicy = "no-referrer";
    img.src = photoURL(id);
    el.append(img);
  }
  const dl = node("dl");
  for (const [k, v] of [
    ["Reported substance", f.substance],
    ["Dose on label", f.dose],
    ["Brand", f.brand],
    ["Location", f.location],
  ])
    if (v) dl.append(node("dt", k), node("dd", v));
  if (f.latitude != null) {
    const dd = node("dd");
    dd.append(
      link(
        f.latitude.toFixed(5) + ", " + f.longitude.toFixed(5),
        "https://www.google.com/maps/search/?api=1&query=" +
          f.latitude +
          "," +
          f.longitude,
      ),
    );
    dl.append(node("dt", "Coordinates"), dd);
  }
  el.append(dl);
  let me;
  try {
    me = await api("/v1/me");
  } catch {
    return;
  }
  const actions = node("div");
  actions.className = "actions";
  if (me.username === f.username) {
    actions.append(
      link("Edit entry", "/new?edit=" + id),
      button("Delete entry", async () => {
        if (confirm("Delete this find and its photograph?")) {
          await api("/v1/finds/" + id, "DELETE");
          location.assign("/mine");
        }
      }),
    );
  } else
    actions.append(
      button("Report", async () => {
        await api("/v1/finds/" + id + "/report", "POST");
        statusMessage("Report received.");
      }),
      button("Block author", async () => {
        await api("/v1/blocks", "POST", { username: f.username });
        location.assign("/");
      }),
    );
  el.append(actions);
}
function picture(file) {
  return new Promise((resolve, reject) => {
    if (file.size > 20 * 1024 * 1024)
      return reject(Error("Select a smaller image."));
    const url = URL.createObjectURL(file),
      im = new Image();
    im.onload = () => {
      try {
        const scale = Math.min(1, 1600 / Math.max(im.width, im.height)),
          c = document.createElement("canvas");
        c.width = Math.max(1, Math.round(im.width * scale));
        c.height = Math.max(1, Math.round(im.height * scale));
        const ctx = c.getContext("2d");
        ctx.fillStyle = "white";
        ctx.fillRect(0, 0, c.width, c.height);
        ctx.drawImage(im, 0, 0, c.width, c.height);
        c.toBlob(
          (blob) => {
            if (blob) resolve(blob);
            else reject(Error("Could not prepare the photograph."));
          },
          "image/jpeg",
          0.84,
        );
      } catch (e) {
        reject(e);
      } finally {
        URL.revokeObjectURL(url);
      }
    };
    im.onerror = () => {
      URL.revokeObjectURL(url);
      reject(Error("Could not read the image."));
    };
    im.src = url;
  });
}
async function compose() {
  const f = $("find-form"),
    s = f.elements;
  f.hidden = true;
  const catalogueMatches = new Set();
  let editing = null,
    photoData = null,
    requestId = crypto.randomUUID(),
    lastAttempt;
  function freshSubmission() {
    requestId = crypto.randomUUID();
    lastAttempt = undefined;
  }
  // An unacknowledged submission keeps its key if a card or tab is restored.
  window.addEventListener("pageshow", (event) => {
    if (event.persisted && lastAttempt === undefined) {
      freshSubmission();
      f.querySelector(".primary").disabled = false;
    }
  });
  let current = 0,
    timer,
    photoRevision = 0,
    localPreview = "",
    reading = false;
  let me;
  try {
    me = await api("/v1/me");
  } catch (error) {
    if (error.status !== 401) throw error;
    f.hidden = true;
    signInNotice($("compose-access"));
    return;
  }
  if (!me.username) {
    f.hidden = true;
    $("compose-access").append(
      link(
        "Choose your username to start posting",
        "/settings#account-section",
      ),
    );
    return;
  }
  $("compose-access").textContent = "Posting as @" + me.username;
  const id = new URLSearchParams(location.search).get("edit");
  if (id !== null) {
    if (!/^[1-9]\d*$/.test(id)) throw Error("Invalid find ID.");
    editing = await api("/v1/finds/" + id);
    if (editing.username !== me.username) {
      f.hidden = true;
      throw Error("Only the author can edit this find.");
    }
    for (const n of ["substance", "dose", "brand", "location"])
      s[n].value = editing[n];
    f.querySelector(".primary").textContent = "Save changes";
    $("form-title").textContent = "Edit find";
    $("clear-photo-label").hidden = !editing.hasPhoto;
    if (editing.hasPhoto) {
      $("preview").src = photoURL(id);
      $("preview").hidden = false;
    }
  }
  $("unknown").onclick = () => {
    ++current;
    clearTimeout(timer);
    s.substance.value = "Unknown";
    $("suggestions").replaceChildren();
  };
  s.substance.oninput = () => {
    const q = s.substance.value;
    const seq = ++current;
    clearTimeout(timer);
    $("suggestions").replaceChildren();
    if (q.length >= 2)
      timer = setTimeout(async () => {
        try {
          const rows = await api(
            "/v1/substances?" +
              new URLSearchParams({ q, source: config.source }),
          );
          if (seq === current) {
            for (const name of rows) catalogueMatches.add(name);
            $("suggestions").replaceChildren(
              ...rows.map((n) => node("option", n)),
            );
          }
        } catch {
          if (seq === current)
            statusMessage(
              "Catalogue unavailable. You can still enter the label.",
            );
        }
      }, 240);
  };
  const preview = $("preview");
  function resetPreview() {
    if (localPreview) URL.revokeObjectURL(localPreview);
    localPreview = "";
    photoData = null;
    preview.removeAttribute("src");
    preview.hidden = true;
  }
  function showExisting() {
    if (editing?.hasPhoto && !s.clearPhoto.checked) {
      preview.src = photoURL(editing.id);
      preview.hidden = false;
    }
  }
  s.clearPhoto.onchange = () => {
    ++photoRevision;
    reading = false;
    s.photo.value = "";
    resetPreview();
    showExisting();
  };
  s.photo.onchange = run(async () => {
    const revision = ++photoRevision;
    resetPreview();
    s.clearPhoto.checked = false;
    const file = s.photo.files[0];
    if (!file) {
      reading = false;
      showExisting();
      return;
    }
    reading = true;
    try {
      const blob = await picture(file);
      if (revision !== photoRevision) return;
      photoData = blob;
      localPreview = URL.createObjectURL(blob);
      preview.src = localPreview;
      preview.hidden = false;
    } catch (error) {
      if (revision === photoRevision) {
        s.photo.value = "";
        showExisting();
        throw error;
      }
    } finally {
      if (revision === photoRevision) reading = false;
    }
  });
  f.onsubmit = (e) => {
    e.preventDefault();
    run(async () => {
      const submit = f.querySelector(".primary");
      if (submit.disabled) return;
      if (reading) throw Error("The photograph is still being prepared.");
      const b = {};
      for (const n of ["substance", "dose", "brand", "location"])
        b[n] = s[n].value;
      b.substance = b.substance.trim();
      if (editing && editing.substance === b.substance) {
        b.source = editing.source;
      } else {
        b.source =
          b.substance !== "Unknown" && catalogueMatches.has(b.substance)
            ? config.source
            : "";
      }
      const signature = JSON.stringify([
        b,
        photoRevision,
        s.clearPhoto.checked,
      ]);
      if (lastAttempt !== undefined && lastAttempt !== signature)
        freshSubmission();
      lastAttempt = signature;
      b.requestId = requestId;
      submit.disabled = true;
      try {
        if (photoData)
          b.photo = await new Promise((resolve, reject) => {
            const reader = new FileReader();
            reader.onload = () => resolve(reader.result.split(",")[1]);
            reader.onerror = () =>
              reject(Error("Could not read the photograph."));
            reader.readAsDataURL(photoData);
          });
        else if (s.clearPhoto.checked) b.photo = "";
        const out = await api(
          "/v1/finds" + (editing ? "/" + editing.id : ""),
          editing ? "PATCH" : "POST",
          b,
        );
        freshSubmission();
        location.assign("/finds/" + out.id);
      } catch (error) {
        submit.disabled = false;
        throw error;
      }
    })();
  };
  f.hidden = false;
}
function inputForm(label, secret, submit, fn) {
  const f = node("form"),
    l = node("label", label),
    i = node("input");
  f.method = "post";
  i.required = true;
  i.type = secret ? "password" : "text";
  l.append(i);
  const b = node("button", submit);
  f.append(l, b);
  f.onsubmit = (e) => {
    e.preventDefault();
    if (b.disabled) return;
    b.disabled = true;
    run(async () => {
      try {
        await fn(i.value);
      } finally {
        b.disabled = false;
      }
    })();
  };
  return f;
}
async function clearRevokedToken(digest) {
  const device = tabDevice();
  if (!device) return;
  const bytes = await crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(device.token),
  );
  const hex = Array.from(new Uint8Array(bytes), (n) =>
    n.toString(16).padStart(2, "0"),
  ).join("");
  if (hex === digest && tabDevice()?.token === device.token)
    sessionStorage.removeItem("device");
}
async function accountView(refreshDevice) {
  const el = $("account");
  el.replaceChildren();
  let me;
  try {
    me = await api("/v1/me", "GET", undefined, true);
  } catch (error) {
    if (error.status !== 401) throw error;
    const options = await api("/v1/providers", "GET", undefined, true).catch(
      () => null,
    );
    if (options?.email) {
      el.append(
        inputForm(
          "Email address",
          false,
          "Email me a sign-in link",
          async (email) => {
            await api("/auth/email", "POST", { email }, true);
            statusMessage(
              "Check your inbox for a sign-in link. It expires in 15 minutes.",
            );
          },
        ),
      );
    }
    if (!options || options.google) {
      const google = link("Continue with Google", "/auth/google");
      google.className = "button";
      el.append(google);
    }
    if (!options) {
      el.append(
        inputForm("Mastodon instance", false, "Continue with Mastodon", (v) =>
          location.assign("/auth/mastodon?instance=" + encodeURIComponent(v)),
        ),
      );
    } else if (options.mastodon.length) {
      const form = node("form"),
        label = node("label", "Mastodon instance"),
        select = node("select");
      for (const host of options.mastodon) {
        const option = node("option", host);
        option.value = host;
        select.append(option);
      }
      label.append(select);
      const submit = node("button", "Continue with Mastodon");
      form.append(label, submit);
      form.onsubmit = (event) => {
        event.preventDefault();
        location.assign(
          "/auth/mastodon?instance=" + encodeURIComponent(select.value),
        );
      };
      el.append(form);
    } else if (!options.google && !options.email) {
      el.append(
        node(
          "p",
          "Sign-in will be available once this server's operator configures email, Google or Mastodon.",
        ),
      );
    }
    return;
  }
  if (!me.username) {
    el.append(
      inputForm("Choose your username", false, "Save username", async (v) => {
        await api("/account/name", "POST", { username: v }, true);
        await accountView(refreshDevice);
      }),
    );
    return;
  }
  el.append(node("p", "Signed in as @" + me.username));
  el.append(
    inputForm("Device name", false, "Create device token", async (name) => {
      const t = await api("/account/tokens", "POST", { name }, true);
      const p = node("p", "Copy this token now: " + t.token);
      p.className = "token";
      try {
        await accountView(refreshDevice);
      } finally {
        // The token is returned just once, even if refreshing its list fails.
        el.prepend(p);
      }
    }),
  );
  const rows = await api("/account/tokens", "GET", undefined, true);
  for (const t of rows) {
    const row = node("p", t.name + " ");
    row.append(
      button("Revoke", async () => {
        await api("/account/tokens/" + t.id, "DELETE", undefined, true);
        await clearRevokedToken(t.id);
        refreshDevice();
        await accountView(refreshDevice);
      }),
    );
    el.append(row);
  }
  el.append(
    button("Sign out", async () => {
      await api("/account/logout", "POST", {}, true);
      sessionStorage.removeItem("device");
      location.reload();
    }),
    button("Delete account", async () => {
      if (
        confirm("Permanently delete your account and every find you posted?")
      ) {
        await api("/account", "DELETE", undefined, true);
        sessionStorage.removeItem("device");
        location.reload();
      }
    }),
  );
}
async function settings() {
  const connection = $("connection");
  const deviceForm = $("device-form");
  let verification = 0;
  deviceForm.addEventListener("input", () => {
    ++verification;
  });
  function refreshDevice() {
    ++verification;
    const device = tabDevice();
    connection.elements.server.value = config.server;
    connection.elements.source.value = config.source;
    $("device-target").textContent = new URL(config.server).host;
    deviceForm.elements.username.value = device?.username || "";
    deviceForm.elements.token.value = "";
    $("device-status").textContent = device
      ? "Connected as @" + device.username + " in this tab."
      : "";
    $("disconnect").hidden = !device;
  }
  connection.onsubmit = (event) => {
    event.preventDefault();
    run(() => {
      const server = endpointURL(connection.elements.server.value);
      const source = catalogueURL(connection.elements.source.value);
      if (server !== config.server) sessionStorage.removeItem("device");
      Object.assign(config, { server, source });
      localStorage.setItem("server", server);
      localStorage.setItem("source", source);
      refreshDevice();
      statusMessage("Connection settings saved.");
    })();
  };
  deviceForm.onsubmit = (event) => {
    event.preventDefault();
    run(async () => {
      const attempt = ++verification;
      const server = config.server;
      const username = deviceForm.elements.username.value.trim();
      const token = deviceForm.elements.token.value.trim();
      if (
        !/^[a-z0-9_]{3,30}$/.test(username) ||
        !/^[A-Za-z0-9_-]{43}$/.test(token)
      )
        throw Error(
          "Enter the username and API token issued by this finds server.",
        );
      const device = { server, username, token };
      const identity = await request(
        server,
        "/v1/me",
        "GET",
        undefined,
        device,
      );
      if (config.server !== server || attempt !== verification) return;
      if (identity.username !== username)
        throw Error("The server returned another username.");
      sessionStorage.setItem("device", JSON.stringify(device));
      refreshDevice();
      statusMessage("Device connected.");
    })();
  };
  $("disconnect").onclick = () => {
    sessionStorage.removeItem("device");
    refreshDevice();
    statusMessage("Device token cleared from this tab.");
  };
  window.addEventListener("pagehide", () => {
    deviceForm.elements.token.value = "";
    $("account")
      .querySelectorAll(".token")
      .forEach((element) => element.remove());
  });
  window.addEventListener("pageshow", (event) => {
    if (event.persisted) {
      refreshDevice();
      run(() => accountView(refreshDevice))();
    }
  });
  refreshDevice();
  await accountView(refreshDevice);
}
async function loginView() {
  const token = new URLSearchParams(location.search).get("token") || "";
  // Drop the token from the address bar and history.
  history.replaceState(null, "", "/login");
  // A button press, not page load, consumes the link: mail scanners prefetch URLs.
  $("login-confirm").onclick = run(async () => {
    $("login-confirm").disabled = true;
    try {
      await api("/auth/email/verify", "POST", { token }, true);
      location.assign("/settings");
    } finally {
      $("login-confirm").disabled = false;
    }
  });
}
function loadGoogleMaps(key) {
  return new Promise((resolve, reject) => {
    if (window.google?.maps) return resolve();
    window.groundlogMapsReady = resolve;
    const script = document.createElement("script");
    script.src =
      "https://maps.googleapis.com/maps/api/js?" +
      new URLSearchParams({
        key,
        callback: "groundlogMapsReady",
        loading: "async",
      });
    script.onerror = () => reject(Error("Google Maps could not be loaded."));
    document.head.append(script);
  });
}
async function mapView() {
  const options = await api("/v1/providers", "GET", undefined, true);
  if (!options.mapsKey) {
    $("map").replaceChildren(
      node("p", "The operator has not configured Google Maps for this site."),
    );
    return;
  }
  const [finds] = await Promise.all([
    api("/v1/map"),
    loadGoogleMaps(options.mapsKey),
  ]);
  const map = new google.maps.Map($("map"), {
    center: { lat: 20, lng: 0 },
    zoom: 2,
  });
  const info = new google.maps.InfoWindow();
  const bounds = new google.maps.LatLngBounds();
  for (const f of finds) {
    const position = { lat: f.latitude, lng: f.longitude };
    const marker = new google.maps.Marker({ map, position, title: f.substance });
    bounds.extend(position);
    marker.addListener("click", () => {
      // Build nodes rather than HTML: every field is user-supplied text.
      const card = node("div");
      card.className = "map-card";
      if (f.hasPhoto) {
        const img = node("img");
        img.src = photoURL(f.id);
        img.alt = f.substance + " find";
        img.referrerPolicy = "no-referrer";
        card.append(img);
      }
      card.append(
        link(f.substance, "/finds/" + f.id),
        node("div", "@" + f.username + " · " + fmtDate(f.createdAt)),
      );
      if (f.location) card.append(node("div", f.location));
      info.setContent(card);
      info.open({ map, anchor: marker });
    });
  }
  if (finds.length) map.fitBounds(bounds);
  if (finds.length === 1) map.setZoom(14);
}
const main = async () => {
  const path = location.pathname;
  document.querySelectorAll("nav a").forEach((a) => {
    if (a.pathname === path) a.setAttribute("aria-current", "page");
  });
  document.title =
    ({
      "/new": "Log a find",
      "/mine": "My finds",
      "/settings": "Settings",
      "/map": "Map",
      "/login": "Sign in",
      "/": "Field finds",
    }[path] || "Find details") + " · Groundlog";
  if (path === "/new") {
    $("compose").hidden = false;
    return compose();
  }
  if (path === "/map") {
    $("map-view").hidden = false;
    return mapView();
  }
  if (path === "/login") {
    $("login").hidden = false;
    return loginView();
  }
  if (path === "/settings") {
    $("settings").hidden = false;
    return settings();
  }
  if (path.startsWith("/finds/")) {
    $("detail").hidden = false;
    return detail(path.split("/")[2]);
  }
  $("feed").hidden = false;
  if (mine) {
    $("feed-title").textContent = "My finds";
    $("feed-summary").textContent = "Your observations and photographs.";
    photos = false;
    $("all").setAttribute("aria-pressed", true);
    $("pictures").setAttribute("aria-pressed", false);
  }
  $("pictures").onclick = run(() => filters(true));
  $("all").onclick = run(() => filters(false));
  $("more").onclick = run(() => feed(false));
  await feed(true);
};
run(main)();
