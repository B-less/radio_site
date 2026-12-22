"use strict";

// Must be well inside listenerWindow in store.go.
const PING_EVERY = 25_000;

for (const form of document.querySelectorAll("form[data-confirm]")) {
  form.addEventListener("submit", (e) => {
    if (!confirm(form.dataset.confirm)) e.preventDefault();
  });
}

const player = document.querySelector("[data-player]");
if (player && player.querySelector("[data-play]")) setUpPlayer(player);

function setUpPlayer(root) {
  const button = root.querySelector("[data-play]");
  const status = root.querySelector("[data-status]");
  const nameOut = root.querySelector("[data-name-out]");
  const dial = root.querySelector("[data-dial]");
  const audio = new Audio();
  audio.preload = "none";
  let station = root.dataset.stream ? { ...root.dataset } : null;
  let on = false;
  let timer;

  function setOn(value) {
    on = value;
    button.classList.toggle("on", on);
    button.setAttribute("aria-label", on ? "Stop" : "Play");
    clearInterval(timer);
  }

  function ping() {
    fetch(`/stations/${station.id}/ping`, { method: "POST" }).catch(() => {});
  }

  function play() {
    setOn(true);
    status.textContent = "Tuning in…";
    audio.src = station.stream;
    // Failures also fire "error", except when the browser blocks playback.
    audio.play().catch((e) => {
      if (e.name === "NotAllowedError") stop("Press play to listen");
    });
  }

  function stop(message) {
    setOn(false);
    // Drop the connection: pausing a live stream would keep downloading it.
    audio.pause();
    audio.removeAttribute("src");
    audio.load();
    status.textContent = message;
  }

  button.addEventListener("click", () => (on ? stop("Stopped") : play()));
  audio.addEventListener("playing", () => {
    if (!on) return;
    status.textContent = "Playing";
    clearInterval(timer);
    ping();
    timer = setInterval(ping, PING_EVERY);
  });
  audio.addEventListener("waiting", () => {
    if (on) status.textContent = "Buffering…";
  });
  audio.addEventListener("ended", () => {
    if (on) stop("The stream ended");
  });
  audio.addEventListener("error", () => {
    if (on) stop("This station isn't answering. It may be off air.");
  });

  if (!dial) return;

  // On the home page the dial chooses the station.
  const links = [...dial.querySelectorAll("a")];
  const needle = dial.querySelector(".needle");
  let current = links[0];

  function point() {
    needle.style.transform = `translateX(${current.offsetLeft + current.offsetWidth / 2}px)`;
  }

  function tune(link) {
    current = link;
    station = { ...link.dataset };
    nameOut.textContent = station.name;
    for (const l of links) l.setAttribute("aria-current", l === link ? "true" : "false");
    point();
  }

  for (const link of links) {
    link.addEventListener("click", (e) => {
      if (e.metaKey || e.ctrlKey || e.shiftKey) return;
      e.preventDefault();
      tune(link);
      play();
    });
  }
  tune(current);
  status.textContent = "Press play, or pick another station";
  new ResizeObserver(point).observe(dial);
}
