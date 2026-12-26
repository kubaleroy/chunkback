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
const nice = id => id.replace(/^minecraft:/, "").replace(/^.*:/, "").replaceAll("_", " ");
const dimName = d => ({ "minecraft:overworld": "Overworld", "minecraft:the_nether": "Nether", "minecraft:the_end": "End" })[d] ?? nice(d);
const day = new Intl.DateTimeFormat(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });
const ago = t => {
  const s = Math.max(0, Date.now() / 1000 - t);
  const [n, u] = s < 90 ? [1, "minute"] : s < 5400 ? [Math.round(s / 60), "minute"] : s < 129600 ? [Math.round(s / 3600), "hour"] : [Math.round(s / 86400), "day"];
  return s < 60 ? "just now" : `${n} ${u}${n === 1 ? "" : "s"} ago`;
};

const S = {
  snaps: [], at: -1, from: -1, follow: true, range: "day", dim: "minecraft:overworld", dims: {}, state: {},
  sites: [], hover: null, area: null, picking: false, tab: "changes", before: false,
};
const cur = () => S.snaps[S.at];

async function api(path, body) {
  const r = await fetch(path, body === undefined ? {} : { method: "POST", headers: { "Content-Type": "application/json", "X-Chunkback": "1" }, body: JSON.stringify(body) });
  const j = await r.json().catch(() => ({ error: `The server answered ${r.status}` }));
  if (r.status === 401 && path !== "api/login") { await login(); return api(path, body); }
  if (!r.ok) throw new Error(j.error);
  return j;
}

let toastTimer;
function toast(msg) {
  $("toast").textContent = msg;
  $("toast").hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => $("toast").hidden = true, 7000);
}
const guard = f => (...a) => Promise.resolve().then(() => f(...a)).catch(e => toast(e.message));

function dialog(...kids) {
  const d = $("dialog");
  d.replaceChildren(...kids.flat().filter(Boolean));
  if (!d.open) d.showModal();
  return d;
}
const closeDialog = () => $("dialog").open && $("dialog").close();

let loginWait;
function login() {
  return loginWait ??= new Promise(done => {
    const pw = el("input", { type: "password", autocomplete: "current-password", "aria-label": "Password" });
    const msg = el("p", {}, "This map is protected.");
    const send = async e => {
      e.preventDefault();
      try { await api("api/login", { password: pw.value }); closeDialog(); loginWait = null; done(); }
      catch (e) { msg.textContent = e.message; pw.select(); }
    };
    dialog(el("form", { onsubmit: send }, el("h2", {}, "Password"), msg, pw, el("div", { class: "row" }, el("button", { class: "go" }, "Open the map"))));
    $("dialog").addEventListener("cancel", e => loginWait && e.preventDefault());
    pw.focus();
  });
}

// ---- map ----
const map = $("map"), g = map.getContext("2d");
const view = { x: 0, z: 0, s: 1 };
let W = 0, H = 0, dpr = 1, dirty = false;
const redraw = () => { if (!dirty) { dirty = true; requestAnimationFrame(paint); } };
const side = () => innerWidth > 760 ? 340 : 0;
const foot = () => $("time").offsetHeight + (innerWidth > 760 ? 0 : $("panel").classList.contains("shut") ? 70 : $("panel").offsetHeight);
const toWorld = (px, py) => [view.x + (px - (W + side()) / 2) / view.s, view.z + (py - (H - foot()) / 2) / view.s];
const toScreen = (x, z) => [(W + side()) / 2 + (x - view.x) * view.s, (H - foot()) / 2 + (z - view.z) * view.s];

const tiles = new Map(); // key + lod -> {img, ok, used}
let loading = 0, tick = 0;
const queue = [];
function tile(snap, r, lod) {
  const id = r.k + lod;
  let t = tiles.get(id);
  if (!t) {
    t = { img: new Image(), ok: false };
    tiles.set(id, t);
    queue.push(() => {
      if (tick - t.used > 3) { tiles.delete(id); return false; } // no longer on screen
      t.img.onload = () => { t.ok = true; loading--; pump(); redraw(); };
      t.img.onerror = () => { loading--; tiles.delete(id); pump(); };
      t.img.src = `tile/${snap}/${encodeURIComponent(S.dim)}/${lod}/${r.x}/${r.z}.png`;
      return true;
    });
  }
  t.used = tick;
  return t;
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
  const regions = S.dims[snap.id]?.[S.dim];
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
  if (tiles.size > 700) for (const [k, t] of tiles) if (tick - t.used > 60) tiles.delete(k);
  if (S.tab === "changes") for (const s of S.sites) if (s.dim === S.dim && (S.small || !small(s))) site(s);
  if (S.tab === "players") players(snap);
  if (S.area && S.area.dim === S.dim) {
    const a = S.area, [x, y] = toScreen(a.x1, a.z1), [x2, y2] = toScreen(a.x2 + 1, a.z2 + 1);
    g.fillStyle = "#e8a33d22"; g.fillRect(x, y, x2 - x, y2 - y);
    g.strokeStyle = "#e8a33d"; g.lineWidth = 2; g.strokeRect(x, y, x2 - x, y2 - y);
  }
  if (S.before) label("Before", W / 2 + side() / 2, 80);
}
function label(t, x, y, color = "#e6e2d8") {
  g.font = "600 13px system-ui, sans-serif";
  const w = g.measureText(t).width + 14;
  g.fillStyle = "#14191be6"; g.fillRect(x - w / 2, y - 12, w, 24);
  g.fillStyle = color; g.textAlign = "center"; g.textBaseline = "middle"; g.fillText(t, x, y);
}
const small = s => count(s.placed) + count(s.removed) < 16;
const count = m => Object.values(m ?? {}).reduce((a, b) => a + b, 0);
function site(s) {
  let [x, y] = toScreen(s.min[0], s.min[2]), [x2, y2] = toScreen(s.max[0] + 1, s.max[2] + 1);
  if (x > W || y > H || x2 < 0 || y2 < 0) return;
  const pad = Math.max(3, (10 - (x2 - x)) / 2);
  x -= pad; y -= pad; x2 += pad; y2 += pad;
  const on = S.hover === s;
  g.lineWidth = on ? 3 : 1.5;
  g.strokeStyle = "#14191b"; g.strokeRect(x - 1.5, y - 1.5, x2 - x + 3, y2 - y + 3);
  g.strokeStyle = count(s.placed) >= count(s.removed) ? "#93bd5c" : "#e0765a";
  g.strokeRect(x, y, x2 - x, y2 - y);
}
function players(snap) {
  for (const p of snap.players ?? []) {
    if (p.dim !== S.dim) continue;
    const [x, y] = toScreen(p.x, p.z);
    g.beginPath(); g.arc(x, y, 6, 0, 7); g.fillStyle = "#e8a33d"; g.fill();
    g.lineWidth = 2; g.strokeStyle = "#14191b"; g.stroke();
    label(p.name || p.uuid.slice(0, 8), x, y - 22);
  }
}
function resize() {
  dpr = devicePixelRatio || 1; W = innerWidth; H = innerHeight;
  map.width = W * dpr; map.height = H * dpr;
  bars(); redraw();
}
addEventListener("resize", resize);

function zoom(f, px = (W + side()) / 2, py = (H - foot()) / 2) {
  const [x, z] = toWorld(px, py);
  view.s = Math.min(24, Math.max(1 / 64, view.s * f));
  const [x2, z2] = toWorld(px, py);
  view.x += x - x2; view.z += z - z2;
  redraw();
}
function look(x1, z1, x2, z2, max = 4) {
  view.x = (x1 + x2) / 2; view.z = (z1 + z2) / 2;
  view.s = Math.max(1 / 64, Math.min(max, (W - side()) * .9 / (x2 - x1 + 1), (H - foot() - 60) * .9 / (z2 - z1 + 1)));
  redraw();
}
function fit() {
  const r = S.dims[cur()?.id]?.[S.dim];
  if (!r?.length) return;
  const xs = r.map(r => r.x), zs = r.map(r => r.z);
  look(Math.min(...xs) * 512, Math.min(...zs) * 512, Math.max(...xs) * 512 + 511, Math.max(...zs) * 512 + 511, 2);
}
map.addEventListener("wheel", e => { e.preventDefault(); zoom(Math.exp(-e.deltaY * (e.deltaMode ? .05 : .0016)), e.clientX, e.clientY); }, { passive: false });
const fingers = new Map();
let gesture = null;
map.addEventListener("pointerdown", e => {
  map.setPointerCapture(e.pointerId);
  fingers.set(e.pointerId, [e.clientX, e.clientY]);
  if (fingers.size === 1 && (S.picking || e.shiftKey)) {
    const [x, z] = toWorld(e.clientX, e.clientY).map(Math.floor);
    gesture = { x, z };
    S.area = { dim: S.dim, x1: x, z1: z, x2: x, z2: z };
  } else gesture = null;
  map.classList.toggle("drag", !gesture);
});
map.addEventListener("pointermove", e => {
  const [wx, wz] = toWorld(e.clientX, e.clientY).map(Math.floor);
  $("coords").textContent = `x ${wx}  z ${wz}`;
  const old = fingers.get(e.pointerId);
  if (!old) return;
  if (gesture && fingers.size === 1) {
    S.area = { dim: S.dim, x1: Math.min(gesture.x, wx), x2: Math.max(gesture.x, wx), z1: Math.min(gesture.z, wz), z2: Math.max(gesture.z, wz) };
  } else if (fingers.size === 1) {
    view.x -= (e.clientX - old[0]) / view.s; view.z -= (e.clientY - old[1]) / view.s;
  } else if (fingers.size === 2) {
    const [a, b] = [...fingers.entries()].find(([id]) => id !== e.pointerId)[1];
    const d0 = Math.hypot(old[0] - a, old[1] - b), d1 = Math.hypot(e.clientX - a, e.clientY - b);
    view.x -= (e.clientX - old[0]) / 2 / view.s; view.z -= (e.clientY - old[1]) / 2 / view.s;
    if (d0 > 10) zoom(d1 / d0, (a + e.clientX) / 2, (b + e.clientY) / 2);
  }
  fingers.set(e.pointerId, [e.clientX, e.clientY]);
  redraw();
});
const lift = e => {
  fingers.delete(e.pointerId);
  map.classList.remove("drag");
  if (gesture && !fingers.size) { gesture = null; pick(false); tab("area"); if (innerWidth <= 760) { const a = S.area; look(a.x1, a.z1, a.x2, a.z2, view.s); } }
};
map.addEventListener("pointerup", lift);
map.addEventListener("pointercancel", lift);
map.addEventListener("keydown", e => {
  const step = 80 / view.s;
  const k = { ArrowLeft: () => view.x -= step, ArrowRight: () => view.x += step, ArrowUp: () => view.z -= step, ArrowDown: () => view.z += step, "+": () => zoom(1.5), "=": () => zoom(1.5), "-": () => zoom(1 / 1.5) }[e.key];
  if (k) { e.preventDefault(); k(); redraw(); }
});
function pick(on) {
  S.picking = on;
  $("select").setAttribute("aria-pressed", on);
  map.classList.toggle("pick", on);
}
const choose = on => { pick(on); if (on && innerWidth <= 760) { $("panel").classList.add("shut"); redraw(); } };
$("select").onclick = () => choose(!S.picking);
$("zoom-in").onclick = () => zoom(1.6);
$("zoom-out").onclick = () => zoom(1 / 1.6);
$("fit").onclick = fit;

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
    const d = new Date(s.time).toLocaleDateString(undefined, { day: "numeric", month: "short" });
    if (d !== lastDay && xs[i] - lastX > 52 && xs[i] < w - 36) { b.fillStyle = "#9aa5a8"; b.fillText(d, xs[i], h - 12); lastX = xs[i]; }
    lastDay = d;
  });
  marks();
}
function marks() {
  $("now").style.left = `${xs[S.at] ?? 0}px`;
  $("from").hidden = S.from < 0 || S.from === S.at;
  $("from").style.left = `${xs[S.from] ?? 0}px`;
  const s = cur(), t = $("track");
  t.setAttribute("aria-valuemin", 0); t.setAttribute("aria-valuemax", S.snaps.length - 1); t.setAttribute("aria-valuenow", S.at);
  if (!s) return;
  const when = day.format(new Date(s.time));
  t.setAttribute("aria-valuetext", when);
  $("when-date").textContent = when;
  $("when-note").textContent = s.problems ? `${s.problems.length} problem${s.problems.length > 1 ? "s" : ""}` : s.label || ago(time(s));
  $("prev").disabled = S.at <= 0;
  $("next").disabled = $("latest").disabled = S.at >= S.snaps.length - 1;
}
const nearest = px => xs.reduce((b, x, i) => Math.abs(x - px) < Math.abs(xs[b] - px) ? i : b, 0);
const loadDims = async s => S.dims[s.id] ??= await api(`api/dims?s=${s.id}`);
let settle;
const go = guard(async (i, quick) => {
  i = Math.max(0, Math.min(S.snaps.length - 1, i));
  if (i === S.at && S.dims[cur().id]) return;
  S.at = i; S.follow = i === S.snaps.length - 1;
  setFrom();
  marks();
  const s = cur();
  await loadDims(s);
  if (cur() !== s) return;
  dimButtons(); redraw();
  clearTimeout(settle);
  settle = setTimeout(refresh, quick ? 250 : 0);
});
function setFrom() {
  const t = time(cur()), d = new Date(cur().time);
  const ref = { hour: t - 3600, day: t - 86400, week: t - 7 * 86400, month: t - 30 * 86400, all: 0, last: null, midnight: new Date(d.getFullYear(), d.getMonth(), d.getDate()) / 1000 }[S.range];
  if (S.range === "last") { S.from = S.at - 1; return; }
  let i = 0;
  while (i + 1 < S.at && time(S.snaps[i + 1]) <= ref) i++;
  S.from = S.at === 0 ? -1 : i;
}
const track = $("track");
track.addEventListener("pointerdown", e => { track.setPointerCapture(e.pointerId); stop(); go(nearest(e.offsetX), true); });
track.addEventListener("pointermove", e => { if (e.buttons) go(nearest(e.clientX - track.getBoundingClientRect().left), true); });
track.addEventListener("keydown", e => {
  const d = { ArrowLeft: -1, ArrowRight: 1, PageUp: -10, PageDown: 10, Home: -1e9, End: 1e9 }[e.key];
  if (d) { e.preventDefault(); go(S.at + d, true); }
});
$("prev").onclick = () => go(S.at - 1);
$("next").onclick = () => go(S.at + 1);
$("latest").onclick = () => go(S.snaps.length - 1);
let playing;
const stop = () => { clearTimeout(playing); playing = null; $("play").classList.remove("on"); $("play").setAttribute("aria-label", "Play"); };
$("play").onclick = guard(async () => {
  if (playing) return stop();
  $("play").classList.add("on"); $("play").setAttribute("aria-label", "Stop");
  let i = S.at >= S.snaps.length - 1 ? 0 : S.at;
  playing = 1;
  const step = async () => {
    if (!playing) return;
    if (i >= S.snaps.length) return stop();
    // Leave out snapshots in which nothing on this map changed.
    const keys = s => JSON.stringify(S.dims[s.id]?.[S.dim]);
    await loadDims(S.snaps[i]);
    while (i + 1 < S.snaps.length && i !== S.at && keys(S.snaps[i]) === keys(cur())) { i++; await loadDims(S.snaps[i]); }
    if (!playing) return;
    await go(i++, true);
    playing = setTimeout(step, 350);
  };
  step();
});

// ---- panel ----
function tab(name) {
  S.tab = name;
  for (const n of ["changes", "area", "players"]) {
    $(n).hidden = n !== name;
    $(`tab-${n}`).setAttribute("aria-selected", n === name);
  }
  $("panel").classList.remove("shut");
  refresh();
}
for (const n of ["changes", "area", "players"]) $(`tab-${n}`).onclick = () => tab(n);
$("tabs").addEventListener("keydown", e => {
  const l = [...$("tabs").children], i = l.indexOf(document.activeElement), d = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
  if (d) { const b = l[(i + d + 3) % 3]; b.focus(); b.click(); }
});
$("grip").onclick = () => { $("panel").classList.toggle("shut"); redraw(); };
function dimButtons() {
  const have = Object.keys(S.dims[cur()?.id] ?? {});
  const order = ["minecraft:overworld", "minecraft:the_nether", "minecraft:the_end"];
  have.sort((a, b) => (order.indexOf(a) + 1 || 9) - (order.indexOf(b) + 1 || 9) || (a < b ? -1 : 1));
  $("dims").hidden = have.length < 2;
  $("dims").replaceChildren(...have.map(d => el("button", { "aria-pressed": String(d === S.dim), onclick: () => setDim(d) }, dimName(d))));
}
function setDim(d, move = true) { if (d === S.dim) return; S.dim = d; dimButtons(); if (move) fit(); redraw(); }

let run = 0;
const refresh = guard(async () => {
  const n = ++run;
  redraw();
  if (!cur()) return empty();
  const fresh = () => n === run;
  await { changes: showChanges, area: showArea, players: showPlayers }[S.tab](fresh);
  redraw();
});
function empty() {
  $("changes").replaceChildren(el("h2", {}, "No snapshots yet"), el("p", {}, S.state.error || "The first one is being taken. This page updates by itself."));
}
const list = (m, n = 4) => {
  const l = Object.entries(m ?? {}).sort((a, b) => b[1] - a[1]);
  return l.slice(0, n).map(([k, v]) => `${fmt(v)} ${nice(k)}`).join(", ") + (l.length > n ? ` and ${l.length - n} more` : "");
};
const tally = (p, r) => [p ? el("span", { class: "plus" }, `+${fmt(p)}`) : null, p && r ? " " : null, r ? el("span", { class: "minus" }, `−${fmt(r)}`) : null];

async function showChanges(fresh) {
  const s = cur(), from = S.snaps[S.from];
  const ranges = [["last", "Last snapshot"], ["hour", "1 hour"], ["day", "24 hours"], ["week", "7 days"], ["month", "30 days"], ["all", "Everything"]];
  const head = [
    el("div", { class: "ranges", role: "group", "aria-label": "Period" }, ranges.map(([k, t]) =>
      el("button", { "aria-pressed": String(S.range === k), onclick: () => { S.range = k; setFrom(); marks(); refresh(); } }, t))),
    s.problems && el("div", { class: "warn" }, el("p", {}, el("b", {}, "Problems in this snapshot")), s.problems.slice(0, 5).map(p => el("p", {}, p)), s.problems.length > 5 && el("p", {}, `and ${s.problems.length - 5} more`)),
  ];
  if (!from) { S.sites = []; $("changes").replaceChildren(...head.filter(Boolean), el("p", {}, "This is the first snapshot, so there is nothing to compare it with.")); return; }
  const wait = setTimeout(() => fresh() && $("changes").replaceChildren(...head.filter(Boolean), el("p", {}, "Comparing…")), 300);
  let sites;
  try { sites = await api(`api/changes?a=${from.id}&b=${s.id}`); } finally { clearTimeout(wait); }
  if (!fresh()) return;
  S.sites = sites; S.hover = null;
  const peek = el("button", { "aria-pressed": "false" }, "Hold to see before");
  const set = v => { S.before = v; loadDims(from).then(redraw); redraw(); };
  peek.onpointerdown = e => { peek.setPointerCapture(e.pointerId); set(true); };
  peek.onpointerup = peek.onpointercancel = () => set(false);
  peek.onkeydown = e => { if (e.key === " " || e.key === "Enter") { e.preventDefault(); set(true); } };
  peek.onkeyup = peek.onblur = () => set(false);
  const big = sites.filter(t => !small(t)), rest = sites.filter(small);
  const cards = l => l.slice(0, 200).map(t => {
    const p = count(t.placed), r = count(t.removed);
    const card = el("button", { class: "card", onclick: () => {
      setDim(t.dim, false);
      S.hover = t;
      document.querySelectorAll(".card.on").forEach(c => c.classList.remove("on"));
      card.classList.add("on");
      const m = 24;
      look(t.min[0] - m, t.min[2] - m, t.max[0] + m, t.max[2] + m, 6);
    }, onpointerenter: () => { S.hover = t; redraw(); } },
      el("span", { class: "head" }, el("b", { class: "num" }, tally(p, r)), el("span", { class: "where num" }, `${t.dim === "minecraft:overworld" ? "" : dimName(t.dim) + " "}${Math.round((t.min[0] + t.max[0]) / 2)}, ${Math.round((t.min[2] + t.max[2]) / 2)}`)),
      bar(p, r),
      p ? el("span", { class: "what" }, "Placed ", list(t.placed, 3)) : null,
      r ? el("span", { class: "what" }, "Removed ", list(t.removed, 3)) : null,
      t.players ? el("span", { class: "what" }, `Seen nearby: ${t.players.join(", ")}`) : null);
    return card;
  });
  const more = rest.length ? el("details", { open: !!S.small, ontoggle: e => { S.small = e.target.open; redraw(); } },
    el("summary", {}, `${rest.length} smaller ${rest.length === 1 ? "change" : "changes"}, fewer than 16 blocks`), ...cards(rest)) : null;
  $("changes").replaceChildren(...head.filter(Boolean),
    el("h2", {}, sites.length ? `${big.length || "No bigger"} ${big.length === 1 ? "place" : "places"} changed since ${day.format(new Date(from.time))}` : `Nothing was built since ${day.format(new Date(from.time))}`),
    ...(sites.length ? [el("div", { class: "row" }, peek)] : [el("p", {}, "Plants, liquids and other things that change by themselves are left out.")]), ...cards(big), ...(more ? [more] : []));
}
function bar(p, r) {
  const b = el("span", { class: "bar" }, el("i"), el("i"));
  b.children[0].style.width = `${p / (p + r) * 100}%`; b.children[1].style.width = `${r / (p + r) * 100}%`;
  return b;
}

async function showArea(fresh) {
  const a = S.area, box = $("area"), s = cur();
  if (!a) {
    box.replaceChildren(el("h2", {}, "Look at one place"), el("p", {}, "Select an area on the map to see when it changed, watch it grow, or bring it back."),
      el("button", { class: "go", onclick: () => choose(true) }, "Select area"));
    return;
  }
  const input = k => {
    const i = el("input", { type: "number", value: String(a[k]), "aria-label": { x1: "West edge", x2: "East edge", z1: "North edge", z2: "South edge" }[k] });
    i.onchange = () => {
      const v = Object.fromEntries(["x1", "x2", "z1", "z2"].map(k => [k, Math.round(+box.querySelector(`[data-k=${k}]`).value) || 0]));
      S.area = { dim: a.dim, x1: Math.min(v.x1, v.x2), x2: Math.max(v.x1, v.x2), z1: Math.min(v.z1, v.z2), z2: Math.max(v.z1, v.z2) };
      refresh();
    };
    i.dataset.k = k;
    return i;
  };
  const q = `dim=${encodeURIComponent(a.dim)}&x1=${a.x1}&z1=${a.z1}&x2=${a.x2}&z2=${a.z2}`;
  const hist = await api(`api/history?${q}`);
  if (!fresh()) return;
  const w = a.x2 - a.x1 + 1, h = a.z2 - a.z1 + 1;
  const byId = new Map(S.snaps.map((s, i) => [s.id, i]));
  box.replaceChildren(
    el("h2", {}, `${dimName(a.dim)}, ${fmt(w)} × ${fmt(h)} blocks`),
    el("div", { class: "box" }, el("span", {}, "x"), input("x1"), input("x2"), el("span", {}, "z"), input("z1"), input("z2")),
    S.state.allowRestore
      ? el("button", { class: "go", onclick: () => askRestore(a, s) }, S.follow ? "Restore…" : "Restore this version")
      : el("p", {}, "Restoring from the map is switched off. Set allow_restore = true in chunkback.toml to use it."),
    el("div", { class: "row" },
      el("button", { onclick: () => timelapse(q) , disabled: w > 1024 || h > 1024 || S.snaps.length < 2 }, "Timelapse"),
      el("button", { onclick: () => look(a.x1, a.z1, a.x2, a.z2, 8) }, "Go to"),
      el("button", { onclick: () => { S.area = null; refresh(); } }, "Clear")),
    el("h2", {}, hist.length ? "When it changed" : "Nothing has changed here since the first snapshot"),
    el("ul", { class: "moments" }, hist.reverse().slice(0, 300).map(e => {
      const i = byId.get(e.id);
      return i == null ? null : el("li", {}, el("button", { class: i === S.at ? "on" : "", onclick: () => go(i) },
        el("span", {}, day.format(new Date(S.snaps[i].time)), S.snaps[i].label && el("small", {}, S.snaps[i].label)), el("span", { class: "num" }, tally(e.placed, e.removed))));
    })));
}
function timelapse(q) {
  const wait = el("div", { class: "spin" }, el("i")), src = `api/timelapse.gif?${q}`;
  const img = el("img", { alt: "Timelapse of the selected area" });
  img.onload = () => wait.remove();
  img.onerror = async () => { const r = await fetch(src); closeDialog(); toast((await r.json().catch(() => ({}))).error ?? "The timelapse could not be made."); };
  dialog(el("h2", {}, "Timelapse"), wait, img, el("div", { class: "row" },
    el("button", { onclick: () => { const l = el("a", { href: src, download: "timelapse.gif" }); l.click(); } }, "Download GIF"),
    el("button", { onclick: closeDialog }, "Close")));
  img.src = src;
}
function askRestore(a, s) {
  if (S.follow) {
    dialog(el("h2", {}, "Pick a moment first"), el("p", {}, "The map shows the world as it is now. Move the time bar, or choose an entry under “When it changed”, until the area looks right. Then restore that version."),
      el("div", { class: "row" }, el("button", { class: "go", onclick: closeDialog }, "OK")));
    return;
  }
  const chunks = ((a.x2 >> 4) - (a.x1 >> 4) + 1) * ((a.z2 >> 4) - (a.z1 >> 4) + 1);
  const live = S.state.running;
  let how, ok = true;
  if (live && !S.state.rcon) { how = "The server is running and RCON is not set up. Stop the server first, or enable RCON in server.properties."; ok = false; }
  else if (live && chunks > S.state.maxLiveChunks) { how = `The area covers ${fmt(chunks)} chunks. While the server runs the limit is ${fmt(S.state.maxLiveChunks)}. Pick a smaller area or stop the server.`; ok = false; }
  else if (live) how = "The server is running and will place the blocks itself. If there is water or lava, time in the game stops for a few seconds. Animals, villagers and dropped items stay as they are.";
  else how = "The server is stopped, so whole 16 × 16 chunks are restored, with everything in them.";
  dialog(el("h2", {}, `Restore to ${day.format(new Date(s.time))}?`),
    el("p", {}, `${fmt(a.x2 - a.x1 + 1)} × ${fmt(a.z2 - a.z1 + 1)} blocks in the ${dimName(a.dim)}, from bottom to top. Anything built here since then will be gone.`),
    el("p", {}, how), ok && el("p", {}, "The current state is saved first, so you can undo this."),
    el("div", { class: "row" }, el("button", { onclick: closeDialog }, "Cancel"),
      ok && el("button", { class: "go", onclick: guard(() => work({ snapshot: s.id, area: a }, "api/restore")) }, "Restore")));
}
async function work(body, path) {
  let j;
  try { j = await api(path, body); } catch (e) { closeDialog(); throw e; }
  dialog(el("h2", {}, j.title), el("div", { class: "spin" }, el("i")), el("p", {}, "This can take a minute. You can close the page; it carries on."));
  while (!j.done) { await new Promise(r => setTimeout(r, 600)); j = await api("api/job"); }
  await load();
  if (j.error) {
    dialog(el("h2", {}, "That did not work"), el("p", {}, j.error), el("div", { class: "row" }, el("button", { onclick: closeDialog }, "Close")));
    return;
  }
  const r = j.result;
  if (!r) return closeDialog();
  go(S.snaps.length - 1);
  const before = S.snaps.findLast(s => s.reason === "before-restore");
  const did = r.blocks || r.entities ? `${fmt(r.blocks ?? 0)} blocks in ${fmt(r.chunks)} chunks were put back.` : r.chunks ? `${fmt(r.chunks)} chunks were put back.` : null;
  dialog(el("h2", {}, "Restored"), did && el("p", {}, did),
    r.differ ? el("p", {}, `${fmt(r.differ)} blocks still differ. Something may have changed them again meanwhile.`) : null,
    (r.notes ?? []).map(n => el("p", {}, n)),
    before && el("p", {}, `The state from before is kept as the snapshot of ${day.format(new Date(before.time))}.`),
    el("div", { class: "row" }, before && el("button", { onclick: guard(() => work({ ...body, snapshot: before.id }, path)) }, "Undo"), el("button", { class: "go", onclick: closeDialog }, "Done")));
}

async function showPlayers(fresh) {
  const s = cur(), box = $("players"), l = [...s.players ?? []].sort((a, b) => b.seen - a.seen);
  if (!l.length) { box.replaceChildren(el("h2", {}, "No players yet"), el("p", {}, "Players appear here once the server has saved them.")); return; }
  box.replaceChildren(el("h2", {}, "Players at this moment"), ...l.map(p => el("button", { class: "card", onclick: guard(() => openPlayer(s, p)) },
    el("span", { class: "head" }, el("b", {}, p.name || p.uuid.slice(0, 8)), el("span", { class: "where num" }, `${dimName(p.dim)} ${Math.round(p.x)}, ${Math.round(p.y)}, ${Math.round(p.z)}`)),
    el("span", { class: "what" }, `Saved ${day.format(new Date(p.seen * 1000))}`))));
}
async function openPlayer(s, p) {
  const v = await api(`api/player?s=${s.id}&id=${p.uuid}`);
  setDim(p.dim, false); view.x = p.x; view.z = p.z; view.s = Math.max(view.s, 1.5); redraw();
  const order = i => ({ head: -5, chest: -4, legs: -3, feet: -2, offhand: -1 })[i.slot] ?? +i.slot;
  const row = i => el("li", {}, el("span", { class: "n num" }, `${fmt(i.count)} ×`), el("span", {}, i.name ? `${i.name} (${nice(i.id)})` : nice(i.id),
    i.enchants && el("small", {}, i.enchants.map(nice).join(", ")), i.contents && el("small", {}, "Contains ", i.contents.map(c => `${fmt(c.count)} ${nice(c.id)}`).join(", "))));
  const items = l => l.length ? el("ul", { class: "items" }, [...l].sort((a, b) => order(a) - order(b)).map(row)) : el("p", {}, "Empty");
  const name = p.name || p.uuid.slice(0, 8);
  $("players").replaceChildren(
    el("button", { onclick: refresh }, "‹ All players"),
    el("div", { class: "row" }, el("h2", {}, `${name}, level ${v.level}`)),
    el("p", {}, `As saved ${day.format(new Date(p.seen * 1000))}`),
    ...(S.state.allowRestore && !S.follow ? [el("button", { class: "go", onclick: () => askPlayer(s, p, name) }, "Give this inventory back")] : []),
    ...(S.follow && S.state.allowRestore ? [el("p", {}, "To give back an earlier inventory, move the time bar to before it was lost.")] : []),
    el("div", { class: "row" }), el("h2", {}, "Inventory"), items(v.items), el("h2", {}, "Ender chest"), items(v.ender));
}
function askPlayer(s, p, name) {
  dialog(el("h2", {}, `Give ${name} this inventory back?`),
    el("p", {}, `Inventory, armour and experience return to ${day.format(new Date(s.time))}. What ${name} carries now is replaced. Position and ender chest stay.`),
    el("p", {}, `${name} has to be offline.`),
    el("div", { class: "row" }, el("button", { onclick: closeDialog }, "Cancel"), el("button", { class: "go", onclick: guard(() => work({ snapshot: s.id, player: p.uuid }, "api/restore")) }, "Give back")));
}

// ---- start ----
function status() {
  const st = S.state, last = S.snaps.at(-1), n = $("status");
  n.classList.toggle("bad", !!st.error);
  n.textContent = st.error ? `Last snapshot failed: ${st.error}` : last ? `${fmt(S.snaps.length)} snapshots, last check ${ago(Math.max(st.checked, time(last)))}` : "Waiting for the first snapshot";
  $("world").textContent = last?.world.name || "Chunkback";
  document.title = last?.world.name ? `${last.world.name} – Chunkback` : "Chunkback";
}
async function load() {
  const st = await api("api/state"), id = cur()?.id, first = S.at < 0;
  S.state = st;
  const changed = st.snapshots.length !== S.snaps.length || st.snapshots.at(-1)?.id !== S.snaps.at(-1)?.id;
  S.snaps = st.snapshots;
  status();
  if (!S.snaps.length) return empty();
  if (!changed) return;
  const i = S.snaps.findIndex(s => s.id === id);
  S.at = S.follow || i < 0 ? S.snaps.length - 1 : i;
  setFrom(); bars();
  await loadDims(cur());
  if (!S.dims[cur().id][S.dim]) S.dim = Object.keys(S.dims[cur().id])[0] ?? S.dim;
  dimButtons();
  if (first) fit();
  await refresh();
}
resize();
guard(load)();
setInterval(() => { if (!document.hidden && !loginWait) load().catch(() => { $("status").classList.add("bad"); $("status").textContent = "No connection to chunkback"; }); }, 15000);
