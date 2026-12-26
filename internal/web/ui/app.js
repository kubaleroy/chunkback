const $ = id => document.getElementById(id);
const el = (tag, props = {}, ...kids) => {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
    else if (k === "class") n.className = v;
    else if (k in n && typeof v !== "string") n[k] = v;
    else n.setAttribute(k, v);
  }
  n.append(...kids.flat().filter(k => k != null && k !== false));
  return n;
};
const fmt = n => n.toLocaleString("en-US").replaceAll(",", "\u202f");
const many = (n, word) => `${fmt(n)} ${word}${n === 1 ? "" : "s"}`;
const sentence = s => s ? s[0].toUpperCase() + s.slice(1) + (/[.!?]$/.test(s) ? "" : ".") : "";
const nice = id => id.replace(/^minecraft:/, "").replace(/^.*:/, "").replaceAll("_", " ");
const dimName = d => ({ "minecraft:overworld": "Overworld", "minecraft:the_nether": "Nether", "minecraft:the_end": "End" })[d] ?? nice(d);
const inDim = d => d === "minecraft:overworld" || d === "minecraft:the_nether" || d === "minecraft:the_end" ? `in the ${dimName(d)}` : `in ${dimName(d)}`;
const size = b => b < 1e6 ? `${fmt(Math.ceil(b / 1e3))} kB` : b < 1e9 ? `${(b / 1e6).toFixed(1)} MB` : `${(b / 1e9).toFixed(1)} GB`;
const parts = { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" };
const thisYear = new Intl.DateTimeFormat(undefined, parts), otherYear = new Intl.DateTimeFormat(undefined, { ...parts, weekday: undefined, year: "numeric" });
const brief = new Intl.DateTimeFormat(undefined, { ...parts, weekday: undefined });
const day = { format: (d, short) => (d.getFullYear() !== new Date().getFullYear() ? otherYear : short ? brief : thisYear).format(d) };
const dayOnly = new Intl.DateTimeFormat(undefined, { day: "numeric", month: "short" });
const ago = t => {
  const s = Math.max(0, Date.now() / 1000 - t);
  const [n, u] = s < 90 ? [1, "minute"] : s < 5400 ? [Math.round(s / 60), "minute"] : s < 129600 ? [Math.round(s / 3600), "hour"] : [Math.round(s / 86400), "day"];
  return s < 60 ? "just now" : `${many(n, u)} ago`;
};
const narrow = matchMedia("(max-width: 600px), (max-width: 760px) and (min-height: 501px)"); // as in style.css

const S = {
  snaps: [], tag: "", at: -1, from: -1, follow: true, range: "day", dim: "minecraft:overworld", dims: {}, state: {},
  sites: [], hover: null, area: null, picking: false, tab: "changes", player: null, before: false, mark: null, offline: false,
};
const cur = () => S.snaps[S.at];

async function api(path, body, signal) {
  let r;
  try {
    r = await fetch(path, body === undefined ? { signal } : { method: "POST", headers: { "Content-Type": "application/json", "X-Chunkback": "1" }, body: JSON.stringify(body) });
  } catch (e) {
    if (e.name === "AbortError") throw e;
    throw Object.assign(new Error("Chunkback does not answer. Is it still running?"), { offline: true });
  }
  const j = await r.json().catch(e => { if (e.name === "AbortError") throw e; return { error: `The server answered ${r.status}` }; });
  if (r.status === 401 && path !== "api/login") { await login(); return api(path, body, signal); }
  if (!r.ok) throw Object.assign(new Error(j.error), { offline: r.status >= 502 });
  return j;
}

let toastTimer;
function toast(msg, good) {
  const t = $("toast");
  t.textContent = sentence(msg);
  t.classList.toggle("good", !!good);
  if (t.matches(":popover-open")) t.hidePopover();
  t.showPopover(); // again, to be above a dialog opened since
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.hidePopover(), 7000);
}
const guard = f => (...a) => Promise.resolve().then(() => f(...a)).catch(e => e.name === "AbortError" || toast(e.message));

function dialog(...kids) {
  const d = $("dialog");
  d.replaceChildren(...kids.flat().filter(Boolean));
  d.querySelector("h2").id = "dialog-title";
  if (!d.open) d.showModal();
  (d.querySelector("[data-focus]") ?? d.querySelector("input, button") ?? d).focus();
  return d;
}
const closeDialog = () => $("dialog").open && $("dialog").close();
const row = (...kids) => el("div", { class: "row" }, ...kids);
const closer = (text = "Close", props = {}) => el("button", { onclick: closeDialog, ...props }, text);
$("dialog").addEventListener("close", () => {
  if (loginWait) return $("dialog").showModal(); // browsers let a second Escape through
  // The button that opened it may have been redrawn since.
  setTimeout(() => { if (document.activeElement === document.body) $(`tab-${S.tab}`).focus({ focusVisible: false }); });
});

let loginWait;
function login() {
  return loginWait ??= new Promise(done => {
    const pw = el("input", { type: "password", autocomplete: "current-password", "aria-label": "Password" });
    const msg = el("p", { role: "status" }, "This map is protected.");
    const send = async e => {
      e.preventDefault();
      try { await api("api/login", { password: pw.value }); loginWait = null; closeDialog(); done(); retryTiles(); }
      catch (e) { msg.textContent = sentence(e.message); pw.select(); }
    };
    dialog(el("form", { onsubmit: send }, el("h2", {}, "Password"), msg, pw, row(el("button", { class: "go" }, "Open the map"))));
  });
}
$("dialog").addEventListener("cancel", e => loginWait && e.preventDefault());

// ---- map ----
const map = $("map"), g = map.getContext("2d");
const view = { x: 0, z: 0, s: 1 };
const FAR = 3e7; // no Minecraft world goes further
let W = 0, H = 0, dpr = 1, side = 0, head = 0, dirty = false;
const redraw = () => { if (!dirty) { dirty = true; requestAnimationFrame(paint); } };
const foot = () => $("time").offsetHeight + (!narrow.matches ? 0 : $("panel").classList.contains("shut") ? 70 : $("panel").offsetHeight);
const midY = () => (head + H - foot()) / 2; // of the part that nothing covers
const toWorld = (px, py) => [view.x + (px - (W + side) / 2) / view.s, view.z + (py - midY()) / view.s];
const toScreen = (x, z) => [(W + side) / 2 + (x - view.x) * view.s, midY() + (z - view.z) * view.s];

const tiles = new Map(); // key + lod -> {img, ok, used, px}
let loading = 0, tick = 0, pixels = 0, failed = 0, failTimer = 0;
const queue = [];
const drop = id => { const t = tiles.get(id); if (t?.ok) pixels -= t.px; tiles.delete(id); };
function tile(snap, r, lod) {
  const id = r.k + lod;
  let t = tiles.get(id);
  if (!t) {
    t = { img: new Image(), ok: false, px: (512 >> lod) ** 2 };
    tiles.set(id, t);
    queue.push(() => {
      if (tick - t.used > 3) { drop(id); return false; } // no longer on screen
      t.img.onload = () => { t.ok = true; pixels += t.px; failed = 0; loading--; pump(); redraw(); };
      t.img.onerror = () => { // try again, but ever less often
        loading--; pump();
        if (!failTimer) failTimer = setTimeout(retryTiles, Math.min(60, 2 << failed++) * 1000);
      };
      t.img.src = `tile/${snap}/${encodeURIComponent(S.dim)}/${lod}/${r.x}/${r.z}.png`;
      return true;
    });
  }
  t.used = tick;
  return t;
}
function retryTiles() {
  clearTimeout(failTimer); failTimer = 0;
  for (const [id, t] of tiles) if (t.img.complete && t.img.src && !t.ok) tiles.delete(id);
  redraw();
}
function pump() {
  while (loading < 6 && queue.length) if (queue.pop()()) loading++;
}
function best(r, lod) { // whatever is loaded for this region, sharpest first
  for (const l of [lod, 0, 1, 2, 3, 4, 5]) { const t = tiles.get(r.k + l); if (t?.ok) { t.used = tick; return t; } }
}
let shown = new Map(); // the last picture drawn at each place, to avoid flashing

function paint() {
  dirty = false; tick++;
  g.setTransform(dpr, 0, 0, dpr, 0, 0);
  g.fillStyle = "#14191b";
  g.fillRect(0, 0, W, H);
  const snap = S.before && S.from >= 0 ? S.snaps[S.from] : cur();
  if (!snap) return;
  const lod = Math.max(0, Math.min(5, Math.floor(-Math.log2(view.s * dpr))));
  const px = 512 * view.s;
  g.imageSmoothingEnabled = view.s * dpr < 1;
  const dims = S.dims[snap.id], regions = dims?.[S.dim];
  if (regions) {
    const now = new Map();
    for (const r of regions) {
      const [x, y] = toScreen(r.x * 512, r.z * 512);
      if (x > W || y > H || x + px < 0 || y + px < 0) continue;
      const want = tile(snap.id, r, lod);
      const t = want.ok ? want : best(r, lod) ?? shown.get(`${S.dim}${r.x},${r.z}`);
      if (!t) continue;
      now.set(`${S.dim}${r.x},${r.z}`, t);
      const x0 = Math.round(x * dpr) / dpr, y0 = Math.round(y * dpr) / dpr;
      const x1 = Math.round((x + px) * dpr) / dpr, y1 = Math.round((y + px) * dpr) / dpr;
      g.drawImage(t.img, x0, y0, x1 - x0, y1 - y0);
    }
    shown = now;
  }
  pump();
  const room = narrow.matches ? 3e7 : 8e7; // pixels, at 4 bytes each
  if (pixels > room) for (const [k, t] of [...tiles].sort((a, b) => a[1].used - b[1].used)) {
    if (pixels < room * .8 || t.used >= tick - 1) break;
    if (t.ok) drop(k);
  }
  if (S.tab === "changes" && !playing) for (const s of S.sites) if (s.dim === S.dim && (S.small || !small(s))) site(s);
  if (S.tab === "players") players(snap);
  if (S.area && S.area.dim === S.dim) {
    const a = S.area;
    g.strokeStyle = "#e8a33d"; g.lineWidth = 2;
    if (S.state.running === false && S.state.allowRestore) { // whole chunks will be restored
      const c = inChunks(a), [x, y] = toScreen(c.x1, c.z1), [x2, y2] = toScreen(c.x2 + 1, c.z2 + 1);
      g.setLineDash([4, 5]); g.lineWidth = 1; g.strokeRect(x, y, x2 - x, y2 - y); g.setLineDash([]); g.lineWidth = 2;
    }
    const [x, y] = toScreen(a.x1, a.z1), [x2, y2] = toScreen(a.x2 + 1, a.z2 + 1);
    g.fillStyle = "#e8a33d22"; g.fillRect(x, y, x2 - x, y2 - y);
    g.strokeRect(x, y, x2 - x, y2 - y);
  }
  if (S.mark && S.mark.dim === S.dim) {
    const [x, y] = toScreen(S.mark.x + .5, S.mark.z + .5);
    for (const [w, c] of [[5, "#14191b"], [2, "#e8a33d"]]) {
      g.lineWidth = w; g.strokeStyle = c; g.beginPath(); g.arc(x, y, 9, 0, 7);
      for (const [a, b] of [[0, 1], [1, 0], [0, -1], [-1, 0]]) { g.moveTo(x + a * 9, y + b * 9); g.lineTo(x + a * 18, y + b * 18); }
      g.stroke();
    }
  }
  if (dims && !regions) label(`There was no ${dimName(S.dim)} yet`, (W + side) / 2, midY());
  if (S.before) label("Before", (W + side) / 2, head + 16);
  remember();
}
function label(t, x, y, taken = []) {
  if (t.length > 28) t = t.slice(0, 27) + "…";
  g.font = "600 13px system-ui, sans-serif";
  const w = g.measureText(t).width + 14;
  if (taken.some(([a, b, c]) => Math.abs(a - x) < (c + w) / 2 && Math.abs(b - y) < 24)) return;
  taken.push([x, y, w]);
  g.fillStyle = "#14191be6"; g.fillRect(x - w / 2, y - 12, w, 24);
  g.fillStyle = "#e6e2d8"; g.textAlign = "center"; g.textBaseline = "middle"; g.fillText(t, x, y);
}
const inChunks = a => ({ x1: a.x1 >> 4 << 4, z1: a.z1 >> 4 << 4, x2: a.x2 >> 4 << 4 | 15, z2: a.z2 >> 4 << 4 | 15 });
const small = s => count(s.placed) + count(s.removed) < 16;
const count = m => Object.values(m ?? {}).reduce((a, b) => a + b, 0);
function siteBox(s) {
  let [x, y] = toScreen(s.min[0], s.min[2]), [x2, y2] = toScreen(s.max[0] + 1, s.max[2] + 1);
  const pad = Math.max(3, (10 - (x2 - x)) / 2);
  return [x - pad, y - pad, x2 + pad, y2 + pad];
}
function site(s) {
  const [x, y, x2, y2] = siteBox(s);
  if (x > W || y > H || x2 < 0 || y2 < 0) return;
  const on = S.hover === s;
  g.lineWidth = on ? 3 : 1.5;
  g.strokeStyle = "#14191b"; g.strokeRect(x - 1.5, y - 1.5, x2 - x + 3, y2 - y + 3);
  g.strokeStyle = count(s.placed) >= count(s.removed) ? "#93bd5c" : "#e0765a";
  g.strokeRect(x, y, x2 - x, y2 - y);
}
const who = p => p.name || p.uuid.slice(0, 8);
function players(snap) {
  const taken = [], l = [...snap.players ?? []].sort((a, b) => (b.uuid === S.player) - (a.uuid === S.player) || b.seen - a.seen);
  for (const p of l) {
    if (p.dim !== S.dim) continue;
    const [x, y] = toScreen(p.x, p.z);
    if (x < 0 || y < 0 || x > W || y > H) continue;
    g.beginPath(); g.arc(x, y, 6, 0, 7); g.fillStyle = "#e8a33d"; g.fill();
    g.lineWidth = 2; g.strokeStyle = "#14191b"; g.stroke();
    label(who(p), x, y - 22, taken);
  }
}
function resize() {
  dpr = devicePixelRatio || 1; W = innerWidth; H = innerHeight;
  side = narrow.matches ? 0 : $("panel").offsetWidth;
  head = $("top").offsetHeight;
  map.width = W * dpr; map.height = H * dpr;
  bars(); redraw();
}
addEventListener("resize", resize);

const clampView = () => { view.x = Math.max(-FAR, Math.min(FAR, view.x)); view.z = Math.max(-FAR, Math.min(FAR, view.z)); };
function zoom(f, px = (W + side) / 2, py = midY()) {
  const [x, z] = toWorld(px, py);
  view.s = Math.min(24, Math.max(1 / 256, view.s * f));
  const [x2, z2] = toWorld(px, py);
  view.x += x - x2; view.z += z - z2;
  clampView(); redraw();
}
function look(x1, z1, x2, z2, max = 4) {
  view.x = (x1 + x2 + 1) / 2; view.z = (z1 + z2 + 1) / 2;
  view.s = Math.max(1 / 256, Math.min(max, (W - side) * .9 / (x2 - x1 + 1), (H - foot() - head) * .9 / (z2 - z1 + 1)));
  clampView(); redraw();
}
function fit() {
  const l = S.dims[cur()?.id]?.[S.dim];
  if (!l?.length) return;
  const b = l.reduce((b, { x, z, b: [w, n, e, s] = [0, 0, 31, 31] }) =>
    [Math.min(b[0], x * 32 + w), Math.min(b[1], z * 32 + n), Math.max(b[2], x * 32 + e), Math.max(b[3], z * 32 + s)], [Infinity, Infinity, -Infinity, -Infinity]);
  look(b[0] * 16, b[1] * 16, b[2] * 16 + 15, b[3] * 16 + 15, 2);
}
map.addEventListener("wheel", e => { e.preventDefault(); zoom(Math.exp(-e.deltaY * (e.deltaMode ? .05 : .0016)), e.clientX, e.clientY); }, { passive: false });
const fingers = new Map();
let gesture = null, tap = null;
map.addEventListener("pointerdown", e => {
  map.setPointerCapture(e.pointerId);
  fingers.set(e.pointerId, [e.clientX, e.clientY]);
  tap = fingers.size === 1 ? { x: e.clientX, y: e.clientY } : null;
  if (gesture) { S.area = gesture.old; gesture = null; } // a second finger: moving the map after all
  if (fingers.size === 1 && e.button === 0 && (S.picking || e.shiftKey)) {
    const [x, z] = toWorld(e.clientX, e.clientY).map(Math.floor);
    gesture = { x, z, old: S.area };
  }
  map.classList.toggle("drag", !gesture);
});
const coords = (x, z) => $("coords").textContent = `x ${x}  z ${z}`;
map.addEventListener("pointermove", e => {
  const [wx, wz] = toWorld(e.clientX, e.clientY).map(Math.floor);
  coords(wx, wz);
  const old = fingers.get(e.pointerId);
  if (!old) return;
  if (tap && Math.hypot(e.clientX - tap.x, e.clientY - tap.y) > 5) tap = null;
  if (gesture) {
    if (!tap) S.area = { dim: S.dim, x1: Math.min(gesture.x, wx), x2: Math.max(gesture.x, wx), z1: Math.min(gesture.z, wz), z2: Math.max(gesture.z, wz) };
  } else if (fingers.size === 1) {
    view.x -= (e.clientX - old[0]) / view.s; view.z -= (e.clientY - old[1]) / view.s;
  } else if (fingers.size === 2) {
    const [a, b] = [...fingers.entries()].find(([id]) => id !== e.pointerId)[1];
    const d0 = Math.hypot(old[0] - a, old[1] - b), d1 = Math.hypot(e.clientX - a, e.clientY - b);
    view.x -= (e.clientX - old[0]) / 2 / view.s; view.z -= (e.clientY - old[1]) / 2 / view.s;
    if (d0 > 10) zoom(d1 / d0, (a + e.clientX) / 2, (b + e.clientY) / 2);
  }
  fingers.set(e.pointerId, [e.clientX, e.clientY]);
  clampView(); redraw();
});
map.addEventListener("pointerup", e => {
  fingers.delete(e.pointerId);
  map.classList.remove("drag");
  const t = tap; tap = null;
  if (gesture) {
    if (t) { gesture = null; pick(true); return toast("Drag across the map to select an area", true); }
    gesture = null; pick(false); fillBox(); if ($("toast").matches(":popover-open")) $("toast").hidePopover(); tab("area");
    if (narrow.matches) { const a = S.area; look(a.x1, a.z1, a.x2, a.z2, view.s); }
  } else if (t && S.tab === "changes") openSite(t.x, t.y);
});
map.addEventListener("pointercancel", e => {
  fingers.delete(e.pointerId); tap = null;
  map.classList.remove("drag");
  if (gesture) { S.area = gesture.old; gesture = null; redraw(); }
});
function openSite(x, y) { // the smallest one under the pointer
  const hit = S.sites.filter(s => s.dim === S.dim && (S.small || !small(s))).map(s => [s, siteBox(s)]).filter(([, b]) => x >= b[0] && x <= b[2] && y >= b[1] && y <= b[3])
    .sort(([, a], [, b]) => (a[2] - a[0]) * (a[3] - a[1]) - (b[2] - b[0]) * (b[3] - b[1]))[0];
  if (!hit) return;
  S.hover = hit[0];
  markCard(); redraw();
  if (narrow.matches) shut(false);
  document.querySelector(".card.on")?.scrollIntoView({ block: "nearest" });
}
map.addEventListener("keydown", e => {
  if (e.ctrlKey || e.metaKey || e.altKey) return;
  const step = 80 / view.s;
  const k = { ArrowLeft: () => view.x -= step, ArrowRight: () => view.x += step, ArrowUp: () => view.z -= step, ArrowDown: () => view.z += step, "+": () => zoom(1.5), "=": () => zoom(1.5), "-": () => zoom(1 / 1.5), g: askPlace }[e.key];
  if (k) { e.preventDefault(); k(); clampView(); coords(Math.floor(view.x), Math.floor(view.z)); redraw(); }
});
addEventListener("keydown", e => { if (e.key === "Escape" && S.picking && !$("dialog").open) pick(false); });
function pick(on) {
  S.picking = on;
  $("select").setAttribute("aria-pressed", on);
  map.classList.toggle("pick", on);
}
const choose = on => { pick(on); if (on && narrow.matches) shut(true); };
$("select").onclick = () => choose(!S.picking);
$("zoom-in").onclick = () => zoom(1.6);
$("zoom-out").onclick = () => zoom(1 / 1.6);
$("fit").onclick = fit;
$("goto").onclick = askPlace;

// readPlace understands "120 -340", "120 64 -340" and what F3+C copies.
function readPlace(text) {
  const dim = text.match(/\bin ([\w.-]+:[\w./-]+)/)?.[1];
  const n = (text.includes("@s") ? text.slice(text.indexOf("@s") + 2) : text).match(/-?\d+(\.\d+)?/g)?.map(Number) ?? [];
  const [x, z] = n.length > 2 ? [n[0], n[2]] : n;
  return z === undefined || Math.abs(x) > FAR || Math.abs(z) > FAR ? null : { dim: dim ?? S.dim, x: Math.floor(x), z: Math.floor(z) };
}
let markTimer;
function askPlace() {
  const text = el("input", { type: "text", "aria-label": "Coordinates", placeholder: "120 -340", autocomplete: "off", autocapitalize: "off", spellcheck: false });
  const msg = el("p", { role: "status" }, "Type x and z, or x y z. You can also paste what F3 + C copies in the game.");
  dialog(el("form", { onsubmit: e => {
    e.preventDefault();
    const p = readPlace(text.value);
    if (!p) { msg.textContent = "Type two numbers, like 120 -340."; return text.select(); }
    if (cur() && !S.dims[cur().id]?.[p.dim] && p.dim !== S.dim) { msg.textContent = `This snapshot has no dimension ${p.dim}.`; return; }
    closeDialog();
    setDim(p.dim, false);
    S.mark = p; clearTimeout(markTimer); markTimer = setTimeout(() => { S.mark = null; redraw(); }, 12000);
    view.x = p.x + .5; view.z = p.z + .5; view.s = Math.max(view.s, 2);
    if (narrow.matches) shut(true);
    redraw();
  } }, el("h2", {}, "Go to coordinates"), msg, text, row(closer("Cancel", { type: "button" }), el("button", { class: "go" }, "Go"))));
}

// ---- time ----
const time = s => Date.parse(s.time) / 1000;
// Ages thin out, so the bar is laid out by snapshot, with gaps between days.
let xs = [];
function bars() {
  const c = $("bars"), w = c.clientWidth, h = c.clientHeight, b = c.getContext("2d");
  c.width = w * dpr; c.height = h * dpr;
  b.scale(dpr, dpr);
  const n = S.snaps.length;
  if (!n) return;
  const t = S.snaps.map(time);
  const pos = [0];
  for (let i = 1; i < n; i++) pos.push(pos[i - 1] + 1 + Math.min(6, (t[i] - t[i - 1]) / 86400 * 2));
  const total = pos[n - 1] || 1;
  xs = pos.map(p => n === 1 ? w / 2 : 4 + p / total * (w - 8));
  const gap = n > 1 ? (w - 8) / total : 8;
  const top = Math.max(1, ...S.snaps.map(s => Math.log1p(s.placed + s.removed)));
  let lastDay = "", lastX = -99;
  b.font = "11px system-ui, sans-serif"; b.textBaseline = "top";
  S.snaps.forEach((s, i) => {
    const total = s.placed + s.removed, len = total ? 4 + Math.log1p(total) / top * (h - 24) : 2;
    const bw = Math.max(1, Math.min(8, gap - 1)), up = total ? len * s.placed / total : len;
    b.fillStyle = total ? "#93bd5c" : "#4a565b"; b.fillRect(xs[i] - bw / 2, h - 16 - up, bw, up);
    if (total) { b.fillStyle = "#e0765a"; b.fillRect(xs[i] - bw / 2, h - 16 - len, bw, len - up); }
    if (s.pinned || s.problems) { b.fillStyle = s.problems ? "#e0765a" : "#e8a33d"; b.beginPath(); b.arc(xs[i], 4, 2.5, 0, 7); b.fill(); }
    const d = dayOnly.format(new Date(s.time));
    if (d !== lastDay && xs[i] - lastX > 52 && xs[i] < w - 36) { b.fillStyle = "#9aa5a8"; b.fillText(d, xs[i], h - 12); lastX = xs[i]; }
    lastDay = d;
  });
  marks();
}
function marks() {
  const s = cur(), t = $("track");
  $("now").hidden = !s;
  $("now").style.left = `${xs[S.at] ?? 0}px`;
  $("from").hidden = S.from < 0 || S.from === S.at;
  $("from").style.left = `${xs[S.from] ?? 0}px`;
  $("play").disabled = S.snaps.length < 2;
  $("when").disabled = !s;
  $("prev").disabled = S.at <= 0;
  $("next").disabled = $("latest").disabled = S.at >= S.snaps.length - 1;
  t.setAttribute("aria-valuemin", 0); t.setAttribute("aria-valuemax", Math.max(0, S.snaps.length - 1)); t.setAttribute("aria-valuenow", Math.max(0, S.at));
  if (!s) return;
  const when = day.format(new Date(s.time));
  t.setAttribute("aria-valuetext", when);
  $("when-date").textContent = day.format(new Date(s.time), narrow.matches);
  $("when").classList.toggle("bad", !!s.problems);
  $("when-note").textContent = s.problems ? many(s.problems.length, "problem") : s.label || (s.pinned ? "Kept for good" : ago(time(s)));
}
const nearest = px => xs.reduce((b, x, i) => Math.abs(x - px) < Math.abs(xs[b] - px) ? i : b, 0);
const known = new Map(); // most regions are the same in every snapshot, so share them
const loadDims = async s => {
  if (S.dims[s.id]) return S.dims[s.id];
  const d = await api(`api/dims?s=${s.id}`);
  for (const l of Object.values(d)) l.forEach((r, i) => {
    const k = `${r.k},${r.x},${r.z}`;
    known.has(k) ? l[i] = known.get(k) : known.set(k, r);
  });
  return S.dims[s.id] = d;
};
let settle;
const go = guard(async (i, quick) => {
  i = Math.max(0, Math.min(S.snaps.length - 1, i));
  if (!S.snaps[i] || i === S.at && S.dims[cur().id]) return;
  S.at = i; S.follow = i === S.snaps.length - 1;
  setFrom();
  marks();
  const s = cur();
  await loadDims(s);
  if (cur() !== s) return;
  dimButtons(); redraw();
  clearTimeout(settle);
  if (!playing) settle = setTimeout(refresh, quick ? 250 : 0);
});
const move = (i, quick) => { stop(); go(i, quick); };
function setFrom() {
  const t = time(cur());
  const ref = { hour: t - 3600, day: t - 86400, week: t - 7 * 86400, month: t - 30 * 86400, all: 0 }[S.range];
  if (S.range === "last") { S.from = S.at - 1; return; }
  let i = 0;
  while (i + 1 < S.at && time(S.snaps[i + 1]) <= ref) i++;
  S.from = S.at === 0 ? -1 : i;
}
const track = $("track");
const scrub = e => S.snaps.length && move(nearest(e.clientX - track.getBoundingClientRect().left), true);
track.addEventListener("pointerdown", e => { track.setPointerCapture(e.pointerId); scrub(e); });
track.addEventListener("pointermove", e => { if (e.buttons) scrub(e); });
track.addEventListener("keydown", e => {
  const d = { ArrowLeft: -1, ArrowDown: -1, ArrowRight: 1, ArrowUp: 1, PageDown: -10, PageUp: 10, Home: -1e9, End: 1e9 }[e.key];
  if (d) { e.preventDefault(); move(S.at + d, true); }
});
$("prev").onclick = () => move(S.at - 1);
$("next").onclick = () => move(S.at + 1);
$("latest").onclick = () => move(S.snaps.length - 1);
let playing = 0;
function stop() {
  if (!playing) return;
  playing = 0;
  $("play").classList.remove("on"); $("play").setAttribute("aria-label", "Play");
  refresh();
}
$("play").onclick = async () => {
  if (playing) return stop();
  const me = playing = Date.now();
  $("play").classList.add("on"); $("play").setAttribute("aria-label", "Stop");
  const pause = ms => new Promise(r => setTimeout(r, ms));
  // What can be seen of the map, as one string.
  const looks = s => {
    const [x1, z1] = toWorld(side, 0), [x2, z2] = toWorld(W, H - foot());
    return (S.dims[s.id]?.[S.dim] ?? []).filter(r => r.x * 512 < x2 && r.z * 512 < z2 && r.x * 512 + 512 > x1 && r.z * 512 + 512 > z1).map(r => r.k).join();
  };
  try {
    if (S.at >= S.snaps.length - 1) await go(0, true);
    // Leave out snapshots in which nothing in view changed, and some more
    // when there are very many, so that it takes a minute or two at most.
    const stride = Math.ceil((S.snaps.length - S.at) / 200);
    while (playing === me && S.at < S.snaps.length - 1) {
      const next = pause(350), was = looks(cur());
      let i = Math.min(S.at + stride, S.snaps.length - 1);
      await loadDims(S.snaps[i]);
      while (playing === me && i < S.snaps.length - 1 && looks(S.snaps[i]) === was) await loadDims(S.snaps[++i]);
      await next;
      if (playing === me) await go(i, true);
    }
  } catch (e) { toast(e.message); }
  if (playing === me) stop();
};

const reasons = { manual: "Taken by hand", schedule: "Taken on schedule", "before-restore": "Taken before a restore", "after-restore": "Taken after a restore" };
$("when").onclick = () => {
  stop();
  const s = cur(), st = S.state;
  const name = el("input", { type: "text", maxlength: "200", value: s.label ?? "", placeholder: "For example: castle finished" });
  const keep = el("input", { type: "checkbox", checked: !!s.pinned });
  const save = guard(async e => {
    e.preventDefault();
    const b = e.submitter; b.disabled = true;
    try { await api("api/pin", { id: s.id, pinned: keep.checked, label: name.value }); } finally { b.disabled = false; }
    closeDialog();
    await load();
  });
  const facts = [
    el("h2", {}, day.format(new Date(s.time))),
    el("p", {}, `${reasons[s.reason] ?? "Taken"}, ${ago(time(s))}. ${s.placed + s.removed ? `${many(s.placed, "block")} placed and ${fmt(s.removed)} removed since the snapshot before it.` : "No building since the snapshot before it."}`),
    s.problems && problems(s, 20),
  ];
  const now = st.allowSnapshot && el("button", { type: "button", class: "left", onclick: askSnapshot }, "New snapshot…");
  if (!st.allowRestore) return dialog(...facts, s.label && el("p", {}, `Name: ${s.label}`), s.pinned && el("p", {}, "This snapshot is kept for good."), row(now, closer("Close", { "data-focus": "" })));
  dialog(el("form", { onsubmit: save }, ...facts,
    el("label", {}, "Name", name),
    el("label", { class: "check" }, keep, el("span", {}, "Keep for good", el("small", {}, "Other snapshots are thinned out as they get older."))),
    row(now, closer("Cancel", { type: "button", "data-focus": "" }), el("button", { class: "go" }, "Save"))));
};
function askSnapshot() {
  const name = el("input", { type: "text", maxlength: "200", placeholder: "For example: before the big party" });
  dialog(el("form", { onsubmit: guard(async e => { e.preventDefault(); await work({ label: name.value }, "api/snapshot"); }) },
    el("h2", {}, "Take a snapshot now"), el("label", {}, "Name (optional)", name),
    row(closer("Cancel", { type: "button" }), el("button", { class: "go" }, "Take snapshot"))));
}
$("alert").onclick = () => {
  const st = S.state, last = S.snaps.at(-1), m = Math.round(st.every / 60);
  dialog(el("h2", {}, "The last snapshot failed"), el("p", {}, sentence(st.error)),
    el("p", {}, `${last ? `Changes since ${day.format(new Date(time(last) * 1000))} are not saved.` : "Nothing is saved yet."} ${st.every ? `Chunkback tries again every ${m % 60 ? many(m, "minute") : many(m / 60, "hour")}.` : ""}`),
    row(st.allowSnapshot && el("button", { onclick: askSnapshot }, "Try now…"), closer("Close", { class: "go", "data-focus": "" })));
};
$("snap").onclick = () => { stop(); askSnapshot(); };

// ---- panel ----
const names = ["changes", "area", "players"];
function shut(on) {
  $("panel").classList.toggle("shut", on);
  $("grip").setAttribute("aria-expanded", String(!on));
  for (const n of names) $(n).inert = on; // out of sight, so out of the tab order
  redraw();
}
addEventListener("resize", () => narrow.matches || shut(false));
function tab(name) {
  if (S.tab !== name) S.player = null;
  S.tab = name;
  for (const n of names) {
    $(n).hidden = n !== name;
    $(`tab-${n}`).setAttribute("aria-selected", n === name);
    $(`tab-${n}`).tabIndex = n === name ? 0 : -1;
  }
  shut(false);
  refresh();
}
for (const n of names) $(`tab-${n}`).onclick = () => tab(n);
$("tabs").addEventListener("keydown", e => {
  const l = [...$("tabs").children], i = l.indexOf(document.activeElement), d = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
  if (d) { const b = l[(i + d + 3) % 3]; b.focus(); b.click(); }
});
$("grip").onclick = () => shut(!$("panel").classList.contains("shut"));

// fill replaces what a box shows without moving the focus or, unless the
// content is about something else now, the scroll position.
const about = new Map();
// Redrawing a button between press and release would swallow the click.
let held = null;
$("panel").addEventListener("pointerdown", () => held ??= new Promise(done => {
  const up = () => { removeEventListener("pointerup", up, true); removeEventListener("pointercancel", up, true); setTimeout(() => { held = null; done(); }); };
  addEventListener("pointerup", up, true); addEventListener("pointercancel", up, true);
}), true);
function fill(box, topic, ...kids) {
  if (held) { const n = run; held.then(() => n === run && fill(box, topic, ...kids)); return; }
  const pane = box.closest("section"), a = document.activeElement, f = box.contains(a) && a.dataset.f;
  const top = about.get(box) === topic ? pane.scrollTop : 0;
  about.set(box, topic);
  box.replaceChildren(...kids.flat().filter(Boolean));
  pane.scrollTop = top;
  if (f) (box.querySelector(`[data-f="${CSS.escape(f)}"]`) ?? $(`tab-${S.tab}`)).focus({ preventScroll: true });
}

let dimsShown = "";
function dimButtons() {
  const have = Object.keys({ ...S.dims[S.snaps.at(-1)?.id], ...S.dims[cur()?.id], [S.dim]: 1 });
  const order = ["minecraft:overworld", "minecraft:the_nether", "minecraft:the_end"];
  have.sort((a, b) => (order.indexOf(a) + 1 || 9) - (order.indexOf(b) + 1 || 9) || (a < b ? -1 : 1));
  $("dims").hidden = have.length < 2;
  if (dimsShown !== have.join()) {
    dimsShown = have.join();
    $("dims").replaceChildren(...have.map(d => el("button", { "data-dim": d, title: d, onclick: () => setDim(d) }, dimName(d))));
  }
  for (const b of $("dims").children) {
    b.setAttribute("aria-pressed", String(b.dataset.dim === S.dim));
    if (b.dataset.dim === S.dim) b.scrollIntoView({ block: "nearest", inline: "nearest" });
  }
  head = $("top").offsetHeight;
}
function setDim(d, move = true) { if (d === S.dim) return; S.dim = d; dimButtons(); if (move) fit(); if (S.tab === "area" && !S.area) refresh(); redraw(); }

let run = 0, asking;
const refresh = guard(async () => {
  const n = ++run;
  if (held) { await held; if (n !== run) return; }
  asking?.abort(); asking = new AbortController();
  S.before = false;
  redraw();
  if (!cur()) return empty();
  const fresh = () => n === run;
  await { changes: showChanges, area: showArea, players: showPlayers }[S.tab](fresh, asking.signal);
  redraw();
});
function empty() {
  const p = S.state.progress ?? S.state.job?.progress;
  $("area-title").textContent = "Look at one place";
  fill($("changes"), "empty", el("h2", {}, "No snapshots yet"),
    S.state.error ? [el("p", {}, "The last try failed:"), el("p", { class: "warn" }, S.state.error)] : el("p", {}, "The first one is being taken. For a big world this can take several minutes. This page updates by itself."),
    p && !S.state.error && el("progress", { value: p[0], max: Math.max(1, p[1]), "aria-label": "First snapshot" }));
  fill($("players"), "empty", el("p", {}, "Players appear here after the first snapshot."));
}
const list = (m, n = 4) => {
  const l = Object.entries(m ?? {}).sort((a, b) => b[1] - a[1]);
  return l.slice(0, n).map(([k, v]) => `${fmt(v)} ${nice(k)}`).join(", ") + (l.length > n ? ` and ${l.length - n} more` : "");
};
const tally = (p, r) => [p ? el("span", { class: "plus" }, `+${fmt(p)}`) : null, p && r ? " " : null, r ? el("span", { class: "minus" }, `−${fmt(r)}`) : null];
const problems = (s, n) => el("div", { class: "warn" }, el("p", {}, el("b", {}, "Problems in this snapshot")), s.problems.slice(0, n).map(p => el("p", {}, p)), s.problems.length > n && el("p", {}, `and ${fmt(s.problems.length - n)} more`));

const siteKey = s => `${s.dim} ${s.min} ${s.max}`;
let compared = "";
async function showChanges(fresh, signal) {
  const s = cur(), from = S.snaps[S.from], box = $("changes");
  const ranges = [["last", "Last snapshot"], ["hour", "1 hour"], ["day", "24 hours"], ["week", "7 days"], ["month", "30 days"], ["all", "Everything"]];
  const topic = `${from?.id} ${s.id}`;
  const head = [
    el("div", { class: "ranges", role: "group", "aria-label": "Period" }, ranges.map(([k, t]) =>
      el("button", { "data-f": `range ${k}`, "aria-pressed": String(S.range === k), onclick: () => { S.range = k; setFrom(); marks(); refresh(); } }, t))),
    s.problems && problems(s, 3),
  ];
  if (!from) { S.sites = []; compared = ""; fill(box, topic, ...head, el("p", {}, "This is the first snapshot, so there is nothing to compare it with.")); return; }
  if (compared !== topic) {
    const wait = setTimeout(() => { if (fresh()) { S.sites = []; compared = ""; redraw(); fill(box, topic, ...head, el("p", { role: "status" }, "Comparing… For a big world and a long time this can take a minute.")); } }, 400);
    let sites;
    try { sites = await api(`api/changes?a=${from.id}&b=${s.id}`, undefined, signal); }
    catch (e) { if (fresh()) { S.sites = []; compared = ""; fill(box, topic, ...head, el("p", {}, e.message), el("button", { onclick: refresh }, "Try again")); } return; }
    finally { clearTimeout(wait); }
    if (!fresh()) return;
    const h = S.hover && siteKey(S.hover);
    S.sites = sites; S.hover = sites.find(t => siteKey(t) === h) ?? null; compared = topic;
  }
  const sites = S.sites;
  const peek = el("button", { "data-f": "peek", class: "hold", "aria-pressed": "false" }, "Hold to see before");
  const set = v => { S.before = v; peek.setAttribute("aria-pressed", v); if (v) loadDims(from).then(redraw, () => {}); redraw(); };
  peek.onpointerdown = e => { peek.setPointerCapture(e.pointerId); set(true); };
  peek.onpointerup = peek.onpointercancel = () => set(false);
  peek.oncontextmenu = e => e.preventDefault();
  peek.onkeydown = e => { if (e.key === " " || e.key === "Enter") { e.preventDefault(); set(true); } };
  peek.onkeyup = peek.onblur = () => set(false);
  const big = sites.filter(t => !small(t)), rest = sites.filter(small);
  const cards = l => [...l.slice(0, 200).map(t => {
    const p = count(t.placed), r = count(t.removed), near = t.players ?? [];
    const card = el("button", { class: "card", "data-f": siteKey(t), onclick: () => {
      setDim(t.dim, false);
      S.hover = t; markCard();
      const m = 24;
      look(t.min[0] - m, t.min[2] - m, t.max[0] + m, t.max[2] + m, 6);
    }, onpointerenter: () => { S.hover = t; redraw(); }, onfocus: () => { S.hover = t; redraw(); } },
      el("span", { class: "head" }, el("b", { class: "num" }, tally(p, r)), el("span", { class: "where num" }, `${t.dim === "minecraft:overworld" ? "" : dimName(t.dim) + " "}${Math.round((t.min[0] + t.max[0]) / 2)}, ${Math.round((t.min[2] + t.max[2]) / 2)}`)),
      bar(p, r),
      p ? el("span", { class: "what" }, "Placed ", list(t.placed, 3)) : null,
      r ? el("span", { class: "what" }, "Removed ", list(t.removed, 3)) : null,
      near.length ? el("span", { class: "what" }, `Seen nearby: ${near.slice(0, 5).map(n => /^[0-9a-f-]{36}$/.test(n) ? n.slice(0, 8) : n).join(", ")}${near.length > 5 ? ` and ${near.length - 5} more` : ""}`) : null);
    return card;
  }), l.length > 200 && el("p", {}, `and ${fmt(l.length - 200)} more. Pick a shorter period to see them all.`)];
  const more = rest.length ? el("details", { open: !!S.small, ontoggle: e => { S.small = e.target.open; redraw(); } },
    el("summary", { "data-f": "smaller" }, `${many(rest.length, "smaller change")}, fewer than 16 blocks`), cards(rest).filter(Boolean)) : null;
  const since = day.format(new Date(from.time));
  fill(box, topic, ...head,
    el("h2", {}, big.length ? `${many(big.length, "place")} changed since ${since}` : sites.length ? `Only small changes since ${since}` : `Nothing was built since ${since}`),
    sites.length ? row(peek) : el("p", {}, "Plants, liquids and other things that change by themselves are left out."), ...cards(big), more);
  markCard();
}
function markCard() {
  const k = S.hover && siteKey(S.hover);
  for (const c of document.querySelectorAll(".card")) c.classList.toggle("on", !!k && c.dataset.f === k);
}
function bar(p, r) {
  const b = el("span", { class: "bar" }, el("i"), el("i"));
  b.children[0].style.width = `${p / (p + r) * 100}%`; b.children[1].style.width = `${r / (p + r) * 100}%`;
  return b;
}

// The four inputs stay as they were typed; S.area has them in order.
const corners = ["x1", "x2", "z1", "z2"];
function fillBox() { for (const k of corners) { $(k).value = S.area ? S.area[k] : ""; $(k).removeAttribute("aria-invalid"); } }
function readBox() {
  const v = {};
  let ok = true;
  for (const k of corners) {
    const i = $(k), n = i.value.trim() === "" ? NaN : Math.floor(+i.value);
    const good = Math.abs(n) <= FAR;
    ok &&= good;
    if (good || i.value === "" && !i.validity.badInput) i.removeAttribute("aria-invalid"); else i.setAttribute("aria-invalid", "true");
    v[k] = n;
  }
  if (!ok) return false;
  S.area = { dim: S.area?.dim ?? S.dim, x1: Math.min(v.x1, v.x2), x2: Math.max(v.x1, v.x2), z1: Math.min(v.z1, v.z2), z2: Math.max(v.z1, v.z2) };
  return true;
}
for (const k of corners) {
  $(k).addEventListener("change", () => readBox() && refresh());
  $(k).addEventListener("keydown", e => {
    if (e.key !== "Enter" || !readBox()) return;
    e.preventDefault(); refresh(); showOnMap(S.area);
  });
}
const showOnMap = a => { setDim(a.dim, false); look(a.x1, a.z1, a.x2, a.z2, 8); };

const asQuery = a => `dim=${encodeURIComponent(a.dim)}&x1=${a.x1}&z1=${a.z1}&x2=${a.x2}&z2=${a.z2}`;
// whole takes over what is typed, so that a button never acts on older numbers.
const whole = () => readBox() || toast("Fill in both corners first");
let past = {}; // the last history asked for
async function showArea(fresh, signal) {
  const a = S.area, rest = $("area-rest"), s = cur();
  $("area-hint").hidden = !!a;
  $("area-title").textContent = a ? `${dimName(a.dim)}, ${fmt(a.x2 - a.x1 + 1)} × ${fmt(a.z2 - a.z1 + 1)} blocks` : `Look at one place ${inDim(S.dim)}`;
  if (!a) return fill(rest, "none", el("button", { class: "go", "data-f": "select", onclick: () => choose(true) }, "Select on the map"));
  const q = asQuery(a), key = q + S.tag;
  if (past.key !== key) {
    const list = await api(`api/history?${q}`, undefined, signal);
    if (!fresh()) return;
    past = { key, list: list.reverse() };
  }
  const w = a.x2 - a.x1 + 1, h = a.z2 - a.z1 + 1, wide = w > 1024 || h > 1024;
  const byId = new Map(S.snaps.map((s, i) => [s.id, i]));
  fill(rest, q,
    S.state.allowRestore
      ? el("button", { class: "go", "data-f": "restore", onclick: guard(() => whole() && askRestore(S.area, s)) }, S.follow ? "Restore…" : "Restore this version…")
      : el("p", {}, "Restoring from the map is switched off. Set allow_restore = true in chunkback.toml to use it."),
    row(
      el("button", { "data-f": "lapse", onclick: () => whole() && timelapse(asQuery(S.area)), disabled: wide || S.snaps.length < 2 }, "Timelapse"),
      el("button", { "data-f": "show", onclick: () => whole() && showOnMap(S.area) }, "Show on map"),
      el("button", { "data-f": "clear", onclick: () => { S.area = null; fillBox(); refresh(); } }, "Clear")),
    wide && el("p", {}, "A timelapse can cover at most 1024 × 1024 blocks."),
    el("h2", {}, past.list.length ? "When it changed" : "Nothing was built here since the first snapshot"),
    past.list.length > 0 && el("p", {}, "The numbers are for everything built at that spot, also just outside the area."),
    el("ul", { class: "moments" }, past.list.slice(0, 300).map(e => {
      const i = byId.get(e.id);
      return i == null ? null : el("li", {}, el("button", { class: i === S.at ? "on" : "", "data-f": e.id, ...(i === S.at && { "aria-current": "true" }), onclick: () => move(i) },
        el("span", {}, day.format(new Date(S.snaps[i].time)), S.snaps[i].label && el("small", {}, S.snaps[i].label)), el("span", { class: "num" }, tally(e.placed, e.removed))));
    })),
    past.list.length > 300 && el("p", {}, `and ${fmt(past.list.length - 300)} earlier ones`));
}
function timelapse(q) {
  const src = `api/timelapse.gif?${q}`, wait = el("div", { class: "spin" }, el("i"));
  const img = el("img", { alt: "Timelapse of the selected area" });
  img.onload = () => wait.remove();
  img.onerror = guard(async () => { if (!img.isConnected) return; closeDialog(); await api(src); toast("The timelapse could not be made"); });
  dialog(el("h2", {}, "Timelapse"), wait, img, row(
    el("button", { onclick: () => el("a", { href: src, download: "timelapse.gif" }).click() }, "Download GIF"),
    closer("Close", { "data-focus": "" })));
  img.src = src;
}
async function askRestore(a, s) {
  if (S.follow) {
    dialog(el("h2", {}, "Pick a moment first"), el("p", {}, "The map shows the latest snapshot. Move the time bar, or choose an entry under “When it changed”, until the area looks right. Then restore that version."),
      row(closer("OK", { class: "go" })));
    return;
  }
  await loadFresh();
  const st = S.state, live = st.running, c = inChunks(a), chunks = (c.x2 - c.x1 + 1) / 16 * ((c.z2 - c.z1 + 1) / 16);
  const no = live && !st.rcon ? "The server is running and Chunkback cannot talk to it, because RCON is not set up. Stop the server, or enable RCON in server.properties and restart both."
    : live && chunks > st.maxLiveChunks ? `The area touches ${many(chunks, "chunk")}. While the server runs, at most ${fmt(st.maxLiveChunks)} can be restored at once. Pick a smaller area or stop the server.` : "";
  const how = live ? [
    "Every block in the area, from bottom to top, returns to that moment. Chests and other containers get back what they held then, and missing paintings, item frames and armour stands return. Anything built since is gone.",
    "The server is running and places the blocks itself. Players, animals, villagers and dropped items stay as they are, so ask everyone to step out first. If water, lava or fire is involved, game time stops for a few seconds.",
  ] : [
    `The server is stopped, so whole chunks are restored: x ${c.x1} to ${c.x2}, z ${c.z1} to ${c.z2}, from bottom to top.`,
    "Everything in them returns to that moment: blocks, containers, animals, villagers and dropped items. Anything built or moved in since is gone. Players keep their place and inventory. Do not start the server until it is done.",
  ];
  dialog(el("h2", {}, no ? "This cannot be restored now" : `Restore to ${day.format(new Date(s.time))}?`),
    no ? el("p", {}, no) : [el("p", {}, `${fmt(a.x2 - a.x1 + 1)} × ${fmt(a.z2 - a.z1 + 1)} blocks ${inDim(a.dim)}.`), ...how.map(t => el("p", {}, t)), el("p", {}, "The current state is saved first, so you can undo this.")].flat(),
    row(closer(no ? "OK" : "Cancel"), !no && el("button", { class: "go", onclick: guard(() => work({ snapshot: s.id, area: a }, "api/restore")) }, "Restore")));
}
let working = false;
async function work(body, path) {
  let j;
  try { j = await api(path, body); } catch (e) { closeDialog(); throw e; }
  const id = j.id, title = j.title, note = el("p", { role: "status" }), hint = "This can take a minute. You can close the page; it carries on.";
  note.textContent = hint;
  dialog(el("h2", {}, title), el("div", { class: "spin" }, el("i")), note, row(closer("Hide")));
  working = true;
  try {
    while (!j?.done) {
      await new Promise(r => setTimeout(r, 600));
      try {
        j = await api(`api/job?id=${id}`);
        if (!j) throw new Error("Chunkback was restarted meanwhile, so the outcome is not known. Check the map and the log");
        note.textContent = j.progress ? `${Math.floor(j.progress[0] / Math.max(1, j.progress[1]) * 100)} % done. You can close the page; it carries on.` : hint;
      } catch (e) {
        if (!e.offline) { closeDialog(); throw e; }
        note.textContent = "The connection is lost. Trying again…";
        await new Promise(r => setTimeout(r, 2000));
      }
    }
  } finally { working = false; }
  await load().catch(() => {});
  if (j.error) {
    dialog(el("h2", {}, "That did not work"), el("p", {}, sentence(j.error)), row(closer()));
    return;
  }
  move(S.snaps.length - 1);
  const r = j.result;
  if (!r) { closeDialog(); return toast("The snapshot was taken", true); }
  const before = S.snaps.find(s => s.id === r.before);
  const did = body.player ? "The inventory is back. The player sees it when they join."
    : r.blocks || r.entities ? `${[r.blocks && many(r.blocks, "block"), r.entities && many(r.entities, "decoration")].filter(Boolean).join(" and ")} in ${many(r.chunks, "chunk")} ${(r.blocks ?? 0) + (r.entities ?? 0) === 1 ? "was" : "were"} put back.` : r.chunks ? `${many(r.chunks, "chunk")} ${r.chunks === 1 ? "was" : "were"} put back.` : null;
  const notes = r.notes ?? [];
  dialog(el("h2", {}, did ? "Restored" : "Nothing was changed"), did && el("p", {}, did),
    r.differ ? el("p", {}, `${many(r.differ, "block")} still ${r.differ === 1 ? "differs" : "differ"}. Something may have changed them again meanwhile.`) : null,
    notes.slice(0, 5).map(n => el("p", {}, sentence(n))), notes.length > 5 && el("p", {}, `and ${notes.length - 5} more notes, see the log`),
    before && did && el("p", {}, `The state from before is kept as the snapshot of ${day.format(new Date(before.time))}.`),
    row(before && did && el("button", { onclick: guard(() => work({ ...body, snapshot: before.id }, path)) }, "Undo"), closer("Done", { class: "go", "data-focus": "" })));
}

async function showPlayers(fresh, signal) {
  const s = cur(), l = [...s.players ?? []].sort((a, b) => b.seen - a.seen), one = l.find(p => p.uuid === S.player);
  if (one) return showPlayer(s, one, fresh, signal);
  const back = S.player; S.player = null;
  if (!l.length) return fill($("players"), "list", el("h2", {}, "No players"), el("p", {}, "Players appear here once the server has saved them."));
  fill($("players"), "list", el("h2", {}, "Players at this moment"), back && el("p", {}, "That player was not here yet."), ...l.map(p => el("button", { class: "card", "data-f": p.uuid, onclick: () => {
    S.player = p.uuid;
    setDim(p.dim, false); view.x = p.x; view.z = p.z; view.s = Math.max(view.s, 1.5);
    refresh();
  } },
    el("span", { class: "head" }, el("b", {}, who(p)), el("span", { class: "where num" }, `${dimName(p.dim)} ${Math.round(p.x)}, ${Math.round(p.y)}, ${Math.round(p.z)}`)),
    el("span", { class: "what" }, `Saved ${day.format(new Date(p.seen * 1000))}`))));
}
async function showPlayer(s, p, fresh, signal) {
  const v = await api(`api/player?s=${s.id}&id=${p.uuid}`, undefined, signal);
  if (!fresh()) return;
  const order = i => ({ head: -5, chest: -4, legs: -3, feet: -2, offhand: -1 })[i.slot] ?? +i.slot;
  const line = i => el("li", {}, el("span", { class: "n num" }, `${fmt(i.count)} ×`), el("span", {}, i.name ? `${i.name} (${nice(i.id)})` : nice(i.id),
    i.enchants && el("small", {}, i.enchants.map(nice).join(", ")), i.contents && el("small", {}, "Contains ", i.contents.map(c => `${fmt(c.count)} ${nice(c.id)}`).join(", "))));
  const items = l => l.length ? el("ul", { class: "items" }, [...l].sort((a, b) => order(a) - order(b)).map(line)) : el("p", {}, "Empty");
  const name = who(p), can = S.state.allowRestore;
  fill($("players"), p.uuid,
    row(el("button", { "data-f": "back", onclick: () => { S.player = null; refresh(); } }, "‹ All players")),
    el("h2", {}, `${name}, level ${v.level}`),
    el("p", {}, `As saved ${day.format(new Date(p.seen * 1000))}`),
    can && !S.follow && el("button", { class: "go", "data-f": "give", onclick: guard(() => askPlayer(s, p, name)) }, "Give this inventory back…"),
    can && S.follow && el("p", {}, "To give back an earlier inventory, move the time bar to before it was lost."),
    el("h2", { class: "apart" }, "Inventory"), items(v.items), el("h2", {}, "Ender chest"), items(v.ender));
}
async function askPlayer(s, p, name) {
  await loadFresh();
  if (S.state.running && !S.state.rcon) {
    dialog(el("h2", {}, "This cannot be done now"), el("p", {}, "The server is running, and without RCON Chunkback cannot tell whether the player is online. Stop the server, or enable RCON in server.properties and restart both."), row(closer("OK")));
    return;
  }
  dialog(el("h2", {}, `Give ${name} this inventory back?`),
    el("p", {}, `Inventory, armour and experience return to ${day.format(new Date(p.seen * 1000))}. What ${name} carries now is replaced. Position and ender chest stay as they are.`),
    S.state.running && el("p", {}, `${name} has to be offline.`), el("p", {}, "The current state is saved first, so you can undo this."),
    row(closer("Cancel"), el("button", { class: "go", onclick: guard(() => work({ snapshot: s.id, player: p.uuid }, "api/restore")) }, "Give back")));
}

// ---- address ----
// #x=10&z=-20&zoom=2&dim=minecraft:the_nether&at=20261224-180000&area=1,2,3,4
let written = "", writeTimer;
function remember() {
  if (writeTimer || !cur()) return;
  writeTimer = setTimeout(() => {
    writeTimer = 0;
    const p = [`x=${Math.round(view.x)}`, `z=${Math.round(view.z)}`, `zoom=${+view.s.toPrecision(3)}`];
    if (S.dim !== "minecraft:overworld") p.push(`dim=${S.dim}`);
    if (!S.follow) p.push(`at=${cur().id}`);
    if (S.area) p.push(`area=${corners.map(k => S.area[k]).join()}${S.area.dim !== S.dim ? "," + S.area.dim : ""}`);
    const h = "#" + p.join("&");
    if (h !== written) history.replaceState(null, "", written = h);
  }, 500);
}
const idTime = id => { const m = id.match(/^(\d{4})(\d\d)(\d\d)-(\d\d)(\d\d)(\d\d)$/); return m ? Date.UTC(m[1], m[2] - 1, m[3], m[4], m[5], m[6]) / 1000 : NaN; };
const closest = t => S.snaps.reduce((b, s, i) => Math.abs(time(s) - t) < Math.abs(time(S.snaps[b]) - t) ? i : b, 0);
// follow reads the address and says whether it had a place in it.
function readHash() {
  const p = new URLSearchParams(location.hash.slice(1)), num = k => p.has(k) && p.get(k) !== "" ? +p.get(k) : NaN;
  if (!p.size) return false;
  if (p.has("dim")) S.dim = p.get("dim"); else if (p.has("x")) S.dim = "minecraft:overworld";
  const t = idTime(p.get("at") ?? "");
  if (t) {
    const i = S.snaps.findIndex(s => s.id === p.get("at"));
    S.at = i < 0 ? closest(t) : i;
    if (i < 0) toast("The snapshot in this link is gone. This is the closest one", true);
  } else S.at = S.snaps.length - 1;
  S.follow = S.at === S.snaps.length - 1;
  const a = (p.get("area") ?? "").split(","), n = a.slice(0, 4).map(v => v === "" ? NaN : Math.trunc(+v));
  if (n.length === 4 && n.every(v => Math.abs(v) <= FAR)) {
    S.area = { dim: a[4] ?? S.dim, x1: Math.min(n[0], n[1]), x2: Math.max(n[0], n[1]), z1: Math.min(n[2], n[3]), z2: Math.max(n[2], n[3]) };
    fillBox();
  }
  const x = num("x"), z = num("z"), s = num("zoom");
  if (!(Math.abs(x) <= FAR && Math.abs(z) <= FAR)) return false;
  view.x = x; view.z = z; view.s = s > 0 ? Math.min(24, Math.max(1 / 256, s)) : 1;
  return true;
}
addEventListener("hashchange", guard(async () => { // typed or pasted; our own changes do not get here
  if (!S.snaps.length || location.hash === written) return;
  stop();
  readHash(); setFrom(); marks();
  await loadDims(cur());
  dimButtons(); refresh();
}));

// ---- start ----
function status() {
  const st = S.state, last = S.snaps.at(-1), n = $("status"), j = st.job, p = j ? j.progress : st.progress;
  const bad = S.offline ? "No connection to Chunkback. Trying again…" : "";
  const text = bad || (j ? `${j.title}…` : p && last ? "Taking a snapshot…" : last && st.error ? `${many(S.snaps.length, "snapshot")}, the newest ${ago(time(last))}` : last ? `${many(S.snaps.length, "snapshot")}, last check ${ago(Math.max(st.checked, time(last)))}` : st.error ? "No snapshot yet" : "Taking the first snapshot…");
  n.classList.toggle("bad", !!bad);
  bad ? n.setAttribute("role", "status") : n.removeAttribute("role");
  if (n.textContent !== text) n.textContent = n.title = text;
  if ($("alert").hidden !== !st.error) { $("alert").hidden = !st.error; head = $("top").offsetHeight; redraw(); }
  if (st.error && $("alert-text").textContent !== st.error) $("alert-text").textContent = st.error;
  $("snap").hidden = !st.allowSnapshot;
  $("snap").disabled = !!j;
  const name = last?.world.name || "Chunkback";
  $("world").textContent = $("world").title = name;
  document.title = last?.world.name ? `${name} – Chunkback` : "Chunkback";
}
let loadingState;
const load = () => loadingState ??= loadState().finally(() => loadingState = null);
const loadFresh = async () => { await loadingState?.catch(() => {}); return loadState("&fresh=1"); }; // asks whether the server runs right now
async function loadState(more = "") {
  let st;
  try { st = await api(`api/state?tag=${S.tag}${more}`); }
  catch (e) { S.offline = true; status(); throw e; }
  if (S.offline) { S.offline = false; retryTiles(); if (cur() && !playing) refresh(); }
  S.state = st;
  const old = cur(), first = S.at < 0, list = st.snapshots;
  if (list) { S.snaps = list; S.tag = st.tag; }
  status();
  if (!S.snaps.length) { S.at = -1; marks(); return empty(); }
  if (!list) return;
  if (first) {
    S.at = S.snaps.length - 1;
    const placed = readHash();
    setFrom(); bars();
    await Promise.all([loadDims(cur()), loadDims(S.snaps.at(-1))]);
    if (!S.dims[cur().id][S.dim] && !S.dims[S.snaps.at(-1).id][S.dim]) S.dim = Object.keys(S.dims[cur().id])[0] ?? S.dim;
    dimButtons();
    if (!placed) fit();
    if (S.area) return tab("area");
    refresh();
    return;
  }
  const i = S.snaps.findIndex(s => s.id === old.id);
  S.at = S.follow ? S.snaps.length - 1 : i < 0 ? closest(time(old)) : i;
  if (!S.follow && i < 0) toast("The snapshot you were looking at was thinned out. This is the closest one", true);
  S.follow = S.at === S.snaps.length - 1 && (S.follow || i < 0);
  for (const id in S.dims) if (!S.snaps.some(s => s.id === id)) delete S.dims[id];
  setFrom(); bars();
  await loadDims(cur());
  dimButtons(); redraw();
  if (!playing) refresh(); // not waited for: comparing can take long
}
resize();
let pollTimer;
async function poll() {
  clearTimeout(pollTimer);
  if (!document.hidden && !loginWait && !working) await load().catch(() => {});
  const busy = S.state.job || S.state.progress || S.offline || !S.snaps.length;
  pollTimer = setTimeout(poll, busy ? 3000 : 15000);
}
document.addEventListener("visibilitychange", () => document.hidden || poll());
poll();
