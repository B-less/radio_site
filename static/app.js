"use strict";

document.documentElement.classList.add("js");

const $ = (selector, root = document) => root.querySelector(selector);
const $$ = (selector, root = document) => [...root.querySelectorAll(selector)];

// ---- The player. It lives outside the parts of the page that visit() swaps,
// so the sound carries on while people browse.

// Must be well inside listenerWindow in store.go.
const PING_EVERY = 10_000; // also how soon a new song title shows
const IDLE = "Press play to listen";

const audio = new Audio();
audio.preload = "none";
let station = null; // {id, name, stream}
let on = false;
let status = IDLE;
let pinger;
let heard = false; // whether this station has made a sound since it was chosen
let retries = 0;
let retry;

function play(next) {
  station = next;
  on = true;
  status = "Tuning in…";
  heard = false;
  retries = 0;
  connect();
  if ("mediaSession" in navigator) {
    navigator.mediaSession.metadata = new MediaMetadata({ title: station.name });
  }
  draw();
}

function connect() {
  clearInterval(pinger);
  clearTimeout(retry);
  audio.src = station.stream;
  // Failures also fire "error", except when the browser blocks playback.
  audio.play().catch((e) => {
    if (e.name === "NotAllowedError") stop(IDLE);
  });
}

// lost handles a stream that broke off. That happens when a live show takes
// over from Auto DJ, or when the connection drops, so try again for a while.
function lost(message) {
  if (!on) return;
  if (!heard || retries >= 6) return stop(message);
  retries++;
  setStatus("Reconnecting…");
  clearInterval(pinger);
  clearTimeout(retry);
  retry = setTimeout(connect, Math.min(400 * 2 ** (retries - 1), 8000));
}

function stop(message) {
  on = false;
  status = message;
  clearInterval(pinger);
  clearTimeout(retry);
  // Drop the connection: pausing a live stream would keep downloading it.
  audio.pause();
  audio.removeAttribute("src");
  audio.load();
  draw();
}

function toggle(next) {
  if (on && station.id === next.id) stop("Stopped");
  else play(next);
}

// ping tells the server that someone is listening and learns what's on.
async function ping() {
  const { id } = station;
  try {
    const response = await fetch(`/stations/${id}/ping`, { method: "POST" });
    const { playing } = await response.json();
    if (on && station.id === id && !audio.paused && audio.readyState > 2) {
      retries = 0;
      setStatus(playing);
    }
  } catch {
    // The next ping may get through. The sound doesn't depend on it.
  }
}

function setStatus(text) {
  if (!on) return;
  status = text;
  draw();
}

audio.addEventListener("playing", () => {
  if (!on) return;
  heard = true;
  setStatus("Playing");
  clearInterval(pinger);
  ping();
  pinger = setInterval(ping, PING_EVERY);
});
audio.addEventListener("waiting", () => setStatus("Buffering…"));
audio.addEventListener("ended", () => lost("The station has gone off air"));
audio.addEventListener("error", () => lost("This station isn't answering. It may be off air."));
if ("mediaSession" in navigator) {
  navigator.mediaSession.setActionHandler("pause", () => on && stop("Stopped"));
  navigator.mediaSession.setActionHandler("stop", () => on && stop("Stopped"));
  navigator.mediaSession.setActionHandler("play", () => station && play(station));
}

function stationOf(element) {
  const { id, name, stream } = element.closest("[data-station]").dataset;
  return { id, name, stream };
}

function failed() {
  return !on && status !== IDLE && status !== "Stopped";
}

function setText(element, text) {
  // Only on change, so that screen readers don't repeat it.
  if (element && element.textContent !== text) element.textContent = text;
}

// draw makes every control on the page agree with the player.
function draw() {
  $("#player").hidden = !station;
  if (!station) return;
  const bar = $("[data-player-toggle]");
  bar.classList.toggle("on", on);
  bar.setAttribute("aria-label", `${on ? "Stop" : "Play"} ${station.name}`);
  setText($("[data-player-link]"), station.name);
  $("[data-player-link]").href = `/stations/${station.id}`;
  setText($("[data-player-status]"), status);

  for (const button of $$("[data-toggle]")) {
    const own = stationOf(button);
    const live = on && own.id === station.id;
    button.classList.toggle("on", live);
    if (button.matches("[data-worded]")) setText($("[data-word]", button), live ? "Stop" : "Listen live");
    else button.setAttribute("aria-label", `${live ? "Stop" : "Play"} ${own.name}`);
  }

  const pageStatus = $("[data-status]");
  if (pageStatus) {
    pageStatus.dataset.idle ??= pageStatus.textContent;
    const here = stationOf(pageStatus).id === station.id && on;
    setText(pageStatus, here ? status : station.id === stationOf(pageStatus).id && failed() ? status : pageStatus.dataset.idle);
  }

  const band = $(".dial-band");
  if (!band) return;
  const links = $$("a", band);
  const at = links.findIndex((a) => a.dataset.id === station.id);
  links.forEach((a, i) => a.setAttribute("aria-current", i === at));
  const needle = $(".needle", band);
  needle.hidden = at < 0;
  if (at >= 0) needle.style.left = `${((at + 0.5) / links.length) * 100}%`;
  setText($("[data-dial-name]"), station.name);
  const row = $$("#stations li").findIndex((li) => li.dataset.id === station.id);
  $(".dial-one").style.setProperty("--shift", `${-24 * Math.max(row, 0)}px`);
}

let volume = Number(localStorage.getItem("volume") ?? 80);
function setVolume(value) {
  volume = value;
  audio.volume = volume / 100;
  for (const input of $$("[data-volume]")) input.value = volume;
}

// ---- Moving between pages without reloading, so the player survives.

let visits = 0;
let shownPage = location.pathname + location.search;

async function load(url, options) {
  const response = await fetch(url, options);
  if (!response.headers.get("Content-Type")?.startsWith("text/html")) throw new Error("not a page");
  const page = new DOMParser().parseFromString(await response.text(), "text/html");
  return { page, url: response.url };
}

function swap(page, ids) {
  for (const id of ids) {
    const now = document.getElementById(id);
    const next = page.getElementById(id);
    if (now && next) now.replaceWith(document.adoptNode(next));
  }
  document.title = page.title;
  ready();
}

async function visit(url, { options, push = true, scroll = 0 } = {}) {
  const visitNumber = ++visits;
  const { page, url: finalURL } = await load(url, options);
  if (visitNumber !== visits) return;
  // After a deploy, start over with the new scripts and styles.
  if ($("#app-js", page)?.getAttribute("src") !== $("#app-js").getAttribute("src")) {
    location.href = finalURL;
    return;
  }
  if (push && finalURL !== location.href) {
    history.replaceState({ y: scrollY }, "");
    history.pushState({ y: 0 }, "", finalURL);
  }
  shownPage = location.pathname + location.search;
  swap(page, ["header", "main", "tabbar"]);
  scrollTo(0, scroll);
  $("#main").focus({ preventScroll: true });
}

// refresh updates the search results in place, keeping the cursor in the box.
async function refresh(url) {
  const visitNumber = ++visits;
  const { page } = await load(url);
  if (visitNumber !== visits) return;
  const hidden = $("[data-search] [name=category]", page);
  $("[data-search] [name=category]")?.remove();
  if (hidden) $("[data-search]").prepend(document.adoptNode(hidden));
  history.replaceState(history.state, "", url);
  shownPage = location.pathname + location.search;
  swap(page, ["categories", "dial", "stations"]);
}

function searchURL(form) {
  const params = new URLSearchParams(new FormData(form));
  for (const [key, value] of [...params]) if (!value.trim()) params.delete(key);
  return `${form.getAttribute("action")}${params.size ? `?${params}` : ""}`;
}

history.scrollRestoration = "manual";
scrollTo(0, history.state?.y ?? 0);
addEventListener("pagehide", () => history.replaceState({ y: scrollY }, ""));
addEventListener("popstate", (e) => {
  if (location.pathname + location.search === shownPage) return; // only the #part changed
  visit(location.href, { push: false, scroll: e.state?.y ?? 0 }).catch(() => location.reload());
});

document.addEventListener("click", (e) => {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const target = e.target.closest("a, button");
  if (!target) return;

  if (target.matches("[data-player-toggle]")) return toggle(station);
  if (target.matches("[data-toggle]")) return toggle(stationOf(target));
  if (target.matches("[data-step]")) {
    const rows = $$("#stations li");
    const at = rows.findIndex((li) => li.dataset.id === station?.id);
    const step = Number(target.dataset.step);
    return play(stationOf(rows[at < 0 ? 0 : (at + step + rows.length) % rows.length]));
  }
  if (target.matches("[data-test]")) return testStream(target);
  if (target.matches("[data-copy]")) return copyLink(target);

  if (target.tagName !== "A" || target.target || target.origin !== location.origin) return;
  if (target.hash && target.pathname === location.pathname) return;
  e.preventDefault();
  if (target.matches("[data-tune]")) return play(stationOf(target));
  const go = target.matches("[data-filter]") ? refresh(target.href) : visit(target.href);
  go.catch(() => (location.href = target.href));
});

document.addEventListener("submit", async (e) => {
  const form = e.target;
  if (form.dataset.confirm && !confirm(form.dataset.confirm)) return e.preventDefault();
  e.preventDefault();
  if (form.matches("[data-search]")) return refresh(searchURL(form)).catch(() => (location.href = searchURL(form)));
  if (form.method === "get") return visit(searchURL(form)).catch(() => (location.href = searchURL(form)));

  const button = $("button:not([type=button])", form);
  const label = button.textContent;
  const data = new FormData(form);
  button.disabled = true;
  if (form.dataset.busy) button.textContent = form.dataset.busy;
  const body = form.enctype === "multipart/form-data" ? data : new URLSearchParams(data);
  try {
    await visit(form.action, { options: { method: "POST", body } });
  } catch {
    // Sending it again by itself could do the action twice, so leave that to the person.
    $(".errors", form.parentElement)?.remove();
    const list = document.createElement("ul");
    list.className = "errors";
    list.setAttribute("role", "alert");
    list.append(Object.assign(document.createElement("li"), { textContent: "The site didn't answer. Check your connection and try again." }));
    form.before(list);
  }
  button.disabled = false;
  button.textContent = label;
});

let typing;
document.addEventListener("input", (e) => {
  const input = e.target;
  if (input.matches("[data-volume]")) {
    setVolume(Number(input.value));
    localStorage.setItem("volume", volume);
  }
  const search = input.closest("[data-search]");
  if (search) {
    clearTimeout(typing);
    typing = setTimeout(() => search.isConnected && refresh(searchURL(search)).catch(() => {}), 250);
  }
  if (input.closest("[data-station-form]")) {
    preview();
    if (input.name === "stream_url") showTest("", "");
  }
});

document.addEventListener("change", (e) => {
  if (e.target.closest("[data-autosubmit]")) e.target.form.requestSubmit();
  if (e.target.name === "image") {
    const file = e.target.files[0];
    e.target.setCustomValidity(file && file.size > 5 * 1024 * 1024 ? "Choose an image smaller than 5 MB." : "");
    e.target.reportValidity();
  }
});

// ---- The station form and page

function preview() {
  const form = $("[data-station-form]");
  if (!form) return;
  const { name, description, category, location: place } = form.elements;
  const kind = category.value ? category.selectedOptions[0].text : "";
  setText($("[data-preview=name]"), name.value.trim() || "Station name");
  setText($("[data-preview=description]"), description.value.trim() || "What you play appears here");
  setText($("[data-preview=meta]"), [kind, place.value.trim()].filter(Boolean).join(", "));
}

function showTest(text, tone) {
  const result = $("[data-test-result]");
  result.classList.remove("good", "bad");
  if (tone) result.classList.add(tone);
  setText(result, text);
}

async function testStream(button) {
  const input = button.form.elements.stream_url;
  const address = input.value;
  button.disabled = true;
  showTest("Listening for sound…", "");
  let result;
  try {
    const response = await fetch("/stations/check", { method: "POST", body: new URLSearchParams({ stream_url: address }) });
    result = await response.json();
  } catch {
    result = { ok: false, message: "The test didn't finish. Try again." };
  }
  button.disabled = false;
  if (button.isConnected && input.value === address) showTest(result.message, result.ok ? "good" : "bad");
}

// The broadcast page shows when a show starts or ends without a reload.
setInterval(async () => {
  if (document.hidden || !$("[data-refresh]")) return;
  const at = location.href;
  const visitNumber = visits;
  try {
    const { page } = await load(at);
    const next = $("[data-refresh]", page);
    if (visitNumber === visits && next) $("[data-refresh]")?.replaceWith(document.adoptNode(next));
  } catch {
    // Try again next time.
  }
}, 5000);

async function copyLink(button) {
  try {
    await navigator.clipboard.writeText(location.origin + location.pathname);
    button.textContent = "Link copied";
  } catch {
    prompt("Copy this link:", location.origin + location.pathname);
  }
}

// ready runs whenever new parts of a page have been put in place.
function ready() {
  setVolume(volume);
  if (!station) {
    const first = $("#stations li");
    if (first) station = stationOf(first);
  }
  draw();
  preview();
  if (new URLSearchParams(location.search).has("test")) $("[data-test]")?.click();
}
ready();
