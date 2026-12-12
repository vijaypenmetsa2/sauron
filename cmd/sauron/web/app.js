'use strict';
/* Sauron dashboard — no dependencies. */

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const view = $('#view');

const S = {
  cfg: null,
  nodes: [],
  route: { page: 'overview' },
  detail: null,
  hist: [],
  lastT: 0,
  range: 15 * 60e3,
  sort: { docker: { k: 'cpu', d: -1 }, pve: { k: 'vmid', d: 1 } },
  filter: { docker: '', sensors: '' },
  closedChips: JSON.parse(localStorage.getItem('closedChips') || '{}'),
  charts: [],
  busy: false,
  layout: {},
  editing: false,
};

/* ---------------- formatting ---------------- */
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
const isNum = (v) => typeof v === 'number' && isFinite(v);
function fmtBytes(b, d = 1) {
  if (!isNum(b)) return '—';
  const u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0;
  while (Math.abs(b) >= 1024 && i < u.length - 1) { b /= 1024; i++; }
  return (i === 0 ? Math.round(b) : b.toFixed(b >= 100 ? 0 : d)) + ' ' + u[i];
}
const fmtRate = (b) => (isNum(b) ? fmtBytes(b) + '/s' : '—');
const fmtPct = (v, d = 1) => (isNum(v) ? v.toFixed(d) + '%' : '—');
const fmtTemp = (v) => (isNum(v) ? Math.round(v) + '°C' : '—');
const fmtW = (v) => (isNum(v) ? v.toFixed(v < 10 ? 1 : 0) + ' W' : '—');
const fmtMHz = (v) => (!isNum(v) || v <= 0 ? '—' : v >= 1000 ? (v / 1000).toFixed(2) + ' GHz' : Math.round(v) + ' MHz');
function fmtUptime(s) {
  if (!isNum(s)) return '—';
  const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600), m = Math.floor((s % 3600) / 60);
  return d ? `${d}d ${h}h` : h ? `${h}h ${m}m` : `${m}m`;
}
function ago(ms) {
  if (!ms) return 'never';
  const s = Math.round((Date.now() - ms) / 1000);
  if (s < 60) return s + 's ago';
  if (s < 3600) return Math.round(s / 60) + 'm ago';
  if (s < 86400) return Math.round(s / 3600) + 'h ago';
  return Math.round(s / 86400) + 'd ago';
}
// Normal temperatures stay neutral; colour only flags warm (70°C+) and hot (85°C+).
const tempCls = (v) => (!isNum(v) ? 'dim' : v >= 85 ? 'hot' : v >= 70 ? 'warm' : '');
const loadColor = (v) => (v >= 90 ? 'var(--hot)' : v >= 70 ? 'var(--warn)' : 'var(--accent)');
const barCls = (v) => (v >= 90 ? 'hot' : v >= 75 ? 'warn' : '');
const bar = (pct, cls = '') => `<div class="bar ${cls || barCls(pct)}"><i style="width:${Math.max(0, Math.min(100, pct || 0))}%"></i></div>`;
const osName = (h) => {
  if (!h) return '';
  if (h.os === 'windows') return (h.platform || 'Windows').replace('Microsoft ', '');
  if (h.os === 'darwin') return 'macOS ' + (h.platformVersion || '');
  if (h.model) return `${h.model} · ${h.platform} ${h.platformVersion || ''}`.trim();
  return [h.platform, h.platformVersion].filter(Boolean).join(' ') || h.os;
};
const maxOf = (arr) => arr.reduce((m, v) => (isNum(v) && (m === null || v > m) ? v : m), null);

// kvRows renders label/value pairs, skipping any whose value is missing.
const kvRows = (rows) => rows.filter(([, v]) => isNum(v)).map(([label, v, fmt, cls]) => `<div><span>${label}</span><span class="${cls || ''}">${fmt(v)}</span></div>`).join('');
const fmtKWh = (wh) => (isNum(wh) ? (wh >= 10000 ? (wh / 1000).toFixed(0) : (wh / 1000).toFixed(2)) + ' kWh' : '—');
// wall power for a node = sum of its linked smart plugs that are online
function wallFor(nodeId) {
  const ps = (S.plugs || []).filter((p) => p.nodeId === nodeId && p.online);
  if (!ps.length) return null;
  const sum = (k) => ps.reduce((a, p) => a + (isNum(p[k]) ? p[k] : 0), 0);
  return { w: sum('powerW'), today: sum('todayWh'), month: sum('monthWh') };
}
// VMs: a node with parentId runs on another node; its resources are already
// part of the host's, so totals skip it.
const hostOf = (n) => (n?.parentId ? S.nodes.find((p) => p.id === n.parentId) || null : null);
const guestsOf = (id) => S.nodes.filter((n) => n.parentId === id);
// Machine cards follow the saved order exactly (VMs can be placed anywhere).
function orderedNodes(order) {
  return order ? sortBy(S.nodes, order) : S.nodes.slice();
}
// VMs have no real CPU temperature (only a fake virtual sensor, if anything).
const isVM = (node, host) => !!(hostOf(node) || host?.vm);
const cpuTempOf = (node, host, t) => (isVM(node, host) ? null : t);
const outdated = (ver) => ver && S.cfg && S.cfg.version && ver !== S.cfg.version;

/* ---------------- api ---------------- */
async function api(path, opts = {}) {
  const r = await fetch(path, { headers: { 'Content-Type': 'application/json' }, ...opts });
  const j = await r.json().catch(() => ({}));
  if (r.status === 401 && !path.startsWith('/api/account')) { location.replace('/login'); throw new Error('login required'); }
  if (!r.ok) throw new Error(j.error || r.statusText);
  return j;
}
function toast(msg) {
  const t = $('#toast');
  t.textContent = msg; t.hidden = false;
  clearTimeout(toast._t); toast._t = setTimeout(() => (t.hidden = true), 2600);
}

/* ---------------- routing ---------------- */
function parseRoute() {
  const m = location.hash.match(/^#\/node\/([\w-]+)/);
  return m ? { page: 'node', id: m[1] } : { page: 'overview' };
}
window.addEventListener('hashchange', () => {
  S.route = parseRoute();
  S.detail = null; S.hist = []; S.lastT = 0;
  renderTabs();
  mount();
  tick();
});

/* ---------------- tabs ---------------- */
function renderTabs() {
  const tabs = $('#tabs');
  const active = S.route.page === 'node' ? S.route.id : '';
  let h = `<a class="tab ${active ? '' : 'active'}" href="#/">Overview</a>`;
  for (const n of S.nodes) {
    const t = n.cpu ? `<span class="mini num">${Math.round(n.cpu.usage)}%</span>` : '';
    h += `<a class="tab ${active === n.id ? 'active' : ''}" href="#/node/${n.id}" draggable="true" data-id="${n.id}">
      <span class="dot ${n.online ? 'on' : 'off'}"></span>${esc(n.name)}${hostOf(n) ? '<span class="mini vm-mini">VM</span>' : ''}${t}</a>`;
  }
  tabs.innerHTML = h;
}
// drag to reorder tabs
let dragId = null;
$('#tabs').addEventListener('dragstart', (e) => { const t = e.target.closest('[data-id]'); if (t) { dragId = t.dataset.id; t.classList.add('dragging'); } });
$('#tabs').addEventListener('dragover', (e) => { if (dragId) e.preventDefault(); });
$('#tabs').addEventListener('drop', async (e) => {
  e.preventDefault();
  const t = e.target.closest('[data-id]');
  if (!dragId || !t || t.dataset.id === dragId) return;
  const ids = S.nodes.map((n) => n.id).filter((id) => id !== dragId);
  ids.splice(ids.indexOf(t.dataset.id), 0, dragId);
  S.nodes.sort((a, b) => ids.indexOf(a.id) - ids.indexOf(b.id));
  dragId = null; renderTabs();
  await api('/api/nodes/order', { method: 'POST', body: JSON.stringify(ids) }).catch(() => {});
});
$('#tabs').addEventListener('dragend', () => { dragId = null; $$('.tab.dragging').forEach((t) => t.classList.remove('dragging')); });

/* ---------------- gauges & sparklines ---------------- */
function gauge(v, label, sub, color) {
  const r = 30, c = 2 * Math.PI * r, arc = 0.75;
  const pct = isNum(v) ? Math.max(0, Math.min(100, v)) : 0;
  const col = color || loadColor(pct);
  return `<div class="gauge">
    <svg width="84" height="76" viewBox="0 0 84 76">
      <g transform="rotate(135 42 42)">
        <circle cx="42" cy="42" r="${r}" fill="none" stroke="rgba(255,255,255,.08)" stroke-width="6" stroke-linecap="round" stroke-dasharray="${c * arc} ${c}"/>
        <circle cx="42" cy="42" r="${r}" fill="none" stroke="${col}" stroke-width="6" stroke-linecap="round"
          stroke-dasharray="${(c * arc * pct) / 100} ${c}" style="transition:stroke-dasharray .5s"/>
      </g>
      <text x="42" y="47" text-anchor="middle" fill="var(--text)" font-size="18" font-weight="600" letter-spacing="-0.3" style="font-variant-numeric:tabular-nums">${isNum(v) ? Math.round(v) + '%' : '—'}</text>
    </svg>
    <div class="g-label">${label}</div>
    <div class="g-sub">${sub || '&nbsp;'}</div>
  </div>`;
}

function setupCanvas(cv) {
  const dpr = window.devicePixelRatio || 1;
  const w = cv.clientWidth, h = cv.clientHeight;
  if (cv.width !== Math.round(w * dpr) || cv.height !== Math.round(h * dpr)) {
    cv.width = Math.round(w * dpr); cv.height = Math.round(h * dpr);
  }
  const ctx = cv.getContext('2d');
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, w, h);
  return { ctx, w, h };
}
const css = (v) => getComputedStyle(document.documentElement).getPropertyValue(v).trim();

function drawSpark(cv, pts) {
  const { ctx, w, h } = setupCanvas(cv);
  if (pts.length < 2) return;
  const t0 = pts[0].t, t1 = pts[pts.length - 1].t || t0 + 1;
  const x = (t) => ((t - t0) / (t1 - t0 || 1)) * w;
  const line = (key, color, fill) => {
    ctx.beginPath();
    pts.forEach((p, i) => { const y = h - 2 - ((p[key] || 0) / 100) * (h - 4); i ? ctx.lineTo(x(p.t), y) : ctx.moveTo(x(p.t), y); });
    ctx.strokeStyle = color; ctx.lineWidth = 1.5; ctx.stroke();
    if (fill) {
      ctx.lineTo(w, h); ctx.lineTo(0, h); ctx.closePath();
      const g = ctx.createLinearGradient(0, 0, 0, h);
      g.addColorStop(0, color + '55'); g.addColorStop(1, color + '00');
      ctx.fillStyle = g; ctx.fill();
    }
  };
  line('m', css('--c2'), false);
  line('c', css('--c1'), true);
}

// Power sparkline for a plug: scaled to its own recent peak.
function drawPowerSpark(cv, pts) {
  const { ctx, w, h } = setupCanvas(cv);
  if (pts.length < 2) return;
  const t0 = pts[0].t, t1 = pts[pts.length - 1].t || t0 + 1;
  const hi = Math.max(...pts.map((p) => p.w), 1) * 1.15;
  const x = (t) => ((t - t0) / (t1 - t0 || 1)) * w, y = (v) => h - 2 - (v / hi) * (h - 4);
  const col = css('--c4');
  ctx.beginPath();
  pts.forEach((p, i) => (i ? ctx.lineTo(x(p.t), y(p.w)) : ctx.moveTo(x(p.t), y(p.w))));
  ctx.strokeStyle = col; ctx.lineWidth = 1.5; ctx.stroke();
  ctx.lineTo(w, h); ctx.lineTo(0, h); ctx.closePath();
  const g = ctx.createLinearGradient(0, 0, 0, h);
  g.addColorStop(0, col + '55'); g.addColorStop(1, col + '00');
  ctx.fillStyle = g; ctx.fill();
}

/* ---------------- line chart ---------------- */
class LineChart {
  constructor(canvas, series, opts) {
    this.cv = canvas; this.series = series; this.opts = opts; this.hover = null; this.pts = [];
    canvas.addEventListener('mousemove', (e) => { const r = canvas.getBoundingClientRect(); this.hover = { x: e.clientX - r.left, cx: e.clientX, cy: e.clientY }; this.draw(); });
    canvas.addEventListener('mouseleave', () => { this.hover = null; $('#tooltip').hidden = true; this.draw(); });
  }
  hasData(pts) { return this.series.some((s) => pts.some((p) => isNum(p[s.key]))); }
  setData(pts, range) { this.pts = pts; this.range = range; this.draw(); }
  draw() {
    const { ctx, w, h } = setupCanvas(this.cv);
    const padL = 54, padR = 10, padT = 8, padB = 22;
    const now = this.pts.length ? this.pts[this.pts.length - 1].t : Date.now();
    const t0 = now - this.range, t1 = now;
    const pts = this.pts.filter((p) => p.t >= t0);
    let lo = this.opts.min, hi = this.opts.max;
    const vals = [];
    for (const s of this.series) for (const p of pts) if (isNum(p[s.key])) vals.push(p[s.key]);
    if (lo === undefined) lo = vals.length ? Math.floor(Math.min(...vals) - 5) : 0;
    if (lo < 0 && this.opts.nonNeg !== false) lo = 0;
    if (hi === undefined) {
      hi = vals.length ? Math.max(...vals) : 1;
      hi = hi <= 0 ? 1 : hi * 1.15;
      if (this.opts.minHi) hi = Math.max(hi, this.opts.minHi);
    }
    if (hi <= lo) hi = lo + 1;
    const X = (t) => padL + ((t - t0) / (t1 - t0)) * (w - padL - padR);
    const Y = (v) => padT + (1 - (v - lo) / (hi - lo)) * (h - padT - padB);

    ctx.font = '11px ' + getComputedStyle(document.body).fontFamily;
    ctx.fillStyle = css('--dim'); ctx.strokeStyle = css('--line'); ctx.lineWidth = 1;
    for (let i = 0; i <= 4; i++) {
      const v = lo + ((hi - lo) * i) / 4, y = Math.round(Y(v)) + 0.5;
      ctx.beginPath(); ctx.moveTo(padL, y); ctx.lineTo(w - padR, y); ctx.stroke();
      ctx.textAlign = 'right'; ctx.textBaseline = 'middle';
      ctx.fillText(this.opts.fmt(v, true), padL - 8, y);
    }
    ctx.textAlign = 'center'; ctx.textBaseline = 'top';
    for (let i = 0; i <= 4; i++) {
      const t = t0 + ((t1 - t0) * i) / 4;
      ctx.fillText(new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }), Math.min(Math.max(X(t), padL + 18), w - padR - 18), h - padB + 6);
    }

    for (const s of this.series) {
      const col = css(s.color);
      ctx.beginPath();
      let started = false, firstX = 0, lastX = 0;
      for (let i = 0; i < pts.length; i++) {
        const p = pts[i], v = p[s.key];
        const gap = i > 0 && p.t - pts[i - 1].t > 15000;
        if (!isNum(v) || gap) { if (!isNum(v)) continue; started = false; }
        const xx = X(p.t), yy = Y(v);
        if (!started) { ctx.moveTo(xx, yy); started = true; if (!firstX) firstX = xx; } else ctx.lineTo(xx, yy);
        lastX = xx;
      }
      ctx.strokeStyle = col; ctx.lineWidth = 1.7; ctx.lineJoin = 'round'; ctx.stroke();
      if (s.fill && pts.length > 1 && firstX) {
        ctx.lineTo(lastX, Y(lo)); ctx.lineTo(firstX, Y(lo)); ctx.closePath();
        const g = ctx.createLinearGradient(0, padT, 0, h - padB);
        g.addColorStop(0, col + '40'); g.addColorStop(1, col + '00');
        ctx.fillStyle = g; ctx.fill();
      }
    }

    const tt = $('#tooltip');
    if (this.hover && pts.length) {
      const tx = t0 + ((this.hover.x - padL) / (w - padL - padR)) * (t1 - t0);
      let best = pts[0];
      for (const p of pts) if (Math.abs(p.t - tx) < Math.abs(best.t - tx)) best = p;
      const xx = X(best.t);
      ctx.strokeStyle = css('--line2'); ctx.beginPath(); ctx.moveTo(xx, padT); ctx.lineTo(xx, h - padB); ctx.stroke();
      let rows = '';
      for (const s of this.series) {
        const v = best[s.key];
        if (!isNum(v)) continue;
        ctx.fillStyle = css(s.color); ctx.beginPath(); ctx.arc(xx, Y(v), 3.5, 0, 7); ctx.fill();
        rows += `<div class="tt-row"><i style="background:${css(s.color)}"></i>${s.label}<b>${this.opts.fmt(v)}</b></div>`;
      }
      tt.innerHTML = `<div class="tt-time">${new Date(best.t).toLocaleTimeString()}</div>${rows}`;
      tt.hidden = false;
      const tw = tt.offsetWidth;
      tt.style.left = (this.hover.cx + 16 + tw > innerWidth ? this.hover.cx - tw - 16 : this.hover.cx + 16) + 'px';
      tt.style.top = this.hover.cy - 20 + 'px';
    }
  }
}

/* ---------------- overview ---------------- */
function mount() {
  S.charts = [];
  if (S.route.page === 'overview') { view.innerHTML = ''; renderOverview(); return; }
  view.innerHTML = `<div class="empty"><img class="big-eye" src="favicon.svg"><h2>Seeking…</h2></div>`;
}

function emptyState() {
  return `<div class="empty">
    <img class="big-eye" src="favicon.svg">
    <h2>The Eye sees nothing… yet</h2>
    <p>Summon your first Nazgûl with a one-line install on any Linux, macOS or Windows machine.</p>
    <p style="margin-top:18px"><button class="btn primary" data-action="add">Summon a Nazgûl</button></p>
  </div>`;
}

function renderOverview() {
  if (!S.nodes.length) { view.innerHTML = emptyState(); return; }
  const on = S.nodes.filter((n) => n.online && n.cpu);
  // Totals use physical machines only: a VM's RAM, CPU and traffic are already inside its host's numbers.
  const phys = on.filter((n) => !hostOf(n));
  const vms = on.length - phys.length;
  const avgCpu = phys.length ? phys.reduce((a, n) => a + n.cpu.usage, 0) / phys.length : null;
  const memU = phys.reduce((a, n) => a + n.memory.used, 0), memT = phys.reduce((a, n) => a + n.memory.total, 0);
  const rx = phys.reduce((a, n) => a + n.net.rxBps, 0), tx = phys.reduce((a, n) => a + n.net.txBps, 0);
  const vmNote = vms ? `${vms} VM${vms > 1 ? 's' : ''} counted in ${vms > 1 ? 'their hosts' : 'its host'}` : '';
  let hottest = null;
  for (const n of on) {
    const cands = [['CPU', cpuTempOf(n, n.host, n.cpu.tempC)], ...(n.gpus || []).map((g) => ['GPU', g.tempC]), ...(n.diskTemps || []).map((d) => ['Disk', d.tempC])];
    for (const [what, v] of cands) if (isNum(v) && (!hottest || v > hottest.v)) hottest = { v, what, name: n.name };
  }
  const power = phys.reduce((a, n) => a + (n.cpu.powerW || 0) + (n.gpus || []).reduce((b, g) => b + (g.powerW || 0), 0), 0);

  const stat = (id, label, value, sub, cls = '') => ({ id, html: `<div class="card stat" data-sort-item="${id}"><div class="label">${label}</div><div class="value ${cls}">${value}</div><div class="sub">${sub}</div></div>` });
  const wall = wallTotals();
  const tiles = [
    stat('online', 'Nazgûl online', `${on.length}<small>/ ${S.nodes.length}</small>`, [S.nodes.length - on.length ? S.nodes.length - on.length + ' unreachable' : vms ? '' : 'all accounted for', vmNote].filter(Boolean).join(' · ')),
    stat('cpu', 'Average CPU', fmtPct(avgCpu), `${phys.reduce((a, n) => a + (n.cpu.threads || 0), 0)} threads total`),
    stat('memory', 'Memory', `${memT ? Math.round((memU / memT) * 100) : '—'}<small>%</small>`, `${fmtBytes(memU)} / ${fmtBytes(memT)}`),
    stat('network', 'Network ↓ / ↑', `<span style="font-size:19px">${fmtRate(rx)}</span>`, `↑ ${fmtRate(tx)}`),
    hottest && stat('hottest', 'Hottest', fmtTemp(hottest.v), `${esc(hottest.name)} · ${hottest.what}`, tempCls(hottest.v)),
    wall && stat('wall', 'Wall power', `${Math.round(wall.w)}<small>W</small>`, `${wall.n} plug${wall.n > 1 ? 's' : ''} · today ${fmtKWh(wall.today)}`, 'wall'),
    power && stat('power', 'Measured power', `${Math.round(power)}<small>W</small>`, 'CPU + GPU packages'),
  ].filter(Boolean);

  let h = S.editing ? '' : alertBanner();
  h += S.editing ? `<div class="edit-banner">Drag tiles to rearrange them within their section. Press <b>✓</b> (top right) to save, or <b>Esc</b> to cancel.</div>` : '';
  const lay = activeLayout();
  h += `<div class="grid summary" data-sort-group="summary">${sortBy(tiles, lay.summary).map((t) => t.html).join('')}</div>`;
  h += plugTiles();
  h += `<div class="grid nodes" data-sort-group="nodes">${orderedNodes(lay.nodes).map(nodeCard).join('')}</div>`;
  view.innerHTML = h;
  drawOverviewSparks();
}

function drawOverviewSparks() {
  for (const n of S.nodes) { const cv = $(`#spark-${n.id}`); if (cv) drawSpark(cv, n.spark || []); }
  for (const p of S.plugs || []) { const cv = $(`#pspark-${p.id}`); if (cv) drawPowerSpark(cv, p.spark || []); }
}

function nodeCard(n) {
  if (!n.cpu) {
    return `<a data-sort-item="${n.id}" class="card node-card offline" href="#/node/${n.id}">
      <div class="nc-head"><span class="dot off"></span><div><div class="name">${esc(n.name)}</div><div class="os">${esc(n.address)}</div></div>
      <div class="up">${n.lastSeen ? 'seen ' + ago(n.lastSeen) : 'never connected'}</div></div>
      <div class="err">${esc(n.error || 'waiting for first contact…')}</div></a>`;
  }
  const g = (n.gpus || [])[0];
  const mainDisks = (n.disks || []).slice().sort((a, b) => b.total - a.total).slice(0, 2);
  const diskT = maxOf((n.diskTemps || []).map((d) => d.tempC));
  const gpuGauge = g
    ? gauge(g.usage, 'GPU', g.tempC != null ? `<span class="${tempCls(g.tempC)}">${fmtTemp(g.tempC)}</span>` : '', 'var(--c3)')
    : n.memory.swapTotal ? gauge((n.memory.swapUsed / n.memory.swapTotal) * 100, 'Swap', fmtBytes(n.memory.swapUsed), 'var(--c3)') : '';
  return `<a data-sort-item="${n.id}" class="card node-card ${n.online ? '' : 'offline'} ${hostOf(n) ? 'guest' : ''}" href="#/node/${n.id}">
    <div class="nc-head">
      <span class="dot ${n.online ? 'on' : 'off'}"></span>
      <div><div class="name">${esc(n.name)}</div><div class="os">${hostOf(n) ? `<span class="vm-tag">VM${n.vmid ? ' ' + n.vmid : ''} on ${esc(hostOf(n).name)}</span> · ` : ''}${esc(osName(n.host))} · ${esc(n.host?.arch || '')}</div></div>
      <div class="up">up ${fmtUptime(n.host?.uptime)}<br>${n.online ? n.latencyMs + ' ms' : 'offline · ' + ago(n.lastSeen)}</div>
    </div>
    <div class="gauges">
      ${gauge(n.cpu.usage, 'CPU', isNum(cpuTempOf(n, n.host, n.cpu.tempC)) ? `<span class="${tempCls(n.cpu.tempC)}">${fmtTemp(n.cpu.tempC)}</span>` : fmtMHz(n.cpu.freqMHz))}
      ${gauge(n.memory.usedPercent, 'RAM', fmtBytes(n.memory.used, 1), 'var(--c2)')}
      ${gpuGauge}
    </div>
    <div class="kv">${kvRows([
      ['CPU temp', cpuTempOf(n, n.host, n.cpu.tempC), fmtTemp, tempCls(n.cpu.tempC)],
      ['GPU temp', g?.tempC, fmtTemp, tempCls(g?.tempC)],
      ['Clock', n.cpu.freqMHz > 0 ? n.cpu.freqMHz : null, fmtMHz],
      ['Disk temp', diskT, fmtTemp, tempCls(diskT)],
      ['Net ↓', n.net.rxBps, fmtRate],
      ['Net ↑', n.net.txBps, fmtRate],
      ['Disk R', n.diskR, fmtRate],
      ['Disk W', n.diskW, fmtRate],
      ['Wall power', wallFor(n.id)?.w, fmtW, 'wall'],
      ['Energy today', wallFor(n.id)?.today, fmtKWh],
      ['CPU power', n.cpu.powerW, fmtW],
      ['GPU power', g?.powerW, fmtW],
    ])}</div>
    ${mainDisks.map((d) => `<div class="disk-row"><div class="top"><span>${esc(d.mount)}</span><span><b>${fmtBytes(d.used)}</b> / ${fmtBytes(d.total)}</span></div>${bar(d.usedPercent)}</div>`).join('')}
    <canvas class="spark" id="spark-${n.id}"></canvas>
    <div class="nc-badges">
      ${n.docker ? `<span class="badge accent">🐳 ${n.docker[0]}/${n.docker[1]} containers</span>` : ''}
      ${n.proxmox ? `<span class="badge accent">▣ ${n.proxmox[0]}/${n.proxmox[1]} guests</span>` : ''}
      ${(n.gpus || []).length > 1 ? `<span class="badge">${n.gpus.length} GPUs</span>` : ''}
      ${n.drives ? `<span class="badge ${n.drives[1] ? 'bad' : 'good'}">${n.drives[1] ? '⚠ ' + n.drives[1] + ' of ' + n.drives[0] + (n.drives[0] === 1 ? ' drive' : ' drives') + ' failing' : '✓ ' + n.drives[0] + (n.drives[0] === 1 ? ' drive' : ' drives') + ' healthy'}</span>` : ''}
      ${alertsFor(n.id).length ? `<span class="badge bad">⚠ ${alertsFor(n.id).length} alert${alertsFor(n.id).length > 1 ? 's' : ''}</span>` : ''}
      ${outdated(n.version) ? `<span class="badge warn">⬆ update available</span>` : ''}
      <span class="badge">${n.cpu.threads} threads</span>
    </div>
    ${!n.online && n.error ? `<div class="err">${esc(n.error)}</div>` : ''}
  </a>`;
}

/* ---------------- node detail ---------------- */
const CHARTS = [
  { id: 'cpu', title: 'CPU & Memory', series: [{ key: 'c', label: 'CPU', color: '--c1', fill: true }, { key: 'm', label: 'Memory', color: '--c2' }], opts: { min: 0, max: 100, fmt: (v) => v.toFixed(0) + '%' } },
  { id: 'temp', title: 'Temperatures', series: [{ key: 'ct', label: 'CPU', color: '--c1', fill: true }, { key: 'gt', label: 'GPU', color: '--c3' }, { key: 'dt', label: 'Disk', color: '--c2' }], opts: { fmt: (v) => v.toFixed(0) + '°C', minHi: 50 } },
  { id: 'net', title: 'Network', series: [{ key: 'rx', label: 'Down', color: '--c4', fill: true }, { key: 'tx', label: 'Up', color: '--c2' }], opts: { min: 0, fmt: (v, ax) => (ax ? fmtBytes(v, 0) : fmtRate(v)), minHi: 1024 } },
  { id: 'disk', title: 'Disk I/O', series: [{ key: 'dr', label: 'Read', color: '--c2', fill: true }, { key: 'dw', label: 'Write', color: '--c5' }], opts: { min: 0, fmt: (v, ax) => (ax ? fmtBytes(v, 0) : fmtRate(v)), minHi: 1024 } },
  { id: 'gpu', title: 'GPU Load', series: [{ key: 'gu', label: 'GPU', color: '--c3', fill: true }], opts: { min: 0, max: 100, fmt: (v) => v.toFixed(0) + '%' } },
  { id: 'power', title: 'Power Draw', series: [{ key: 'wp', label: 'Wall', color: '--c4', fill: true }, { key: 'cp', label: 'CPU', color: '--c1' }, { key: 'gp', label: 'GPU', color: '--c3' }], opts: { min: 0, fmt: (v) => v.toFixed(v < 10 ? 1 : 0) + ' W', minHi: 10 } },
];

function mountDetail() {
  view.innerHTML = `
    <div id="d-head"></div>
    <div id="d-notes"></div>
    <div class="grid tiles" id="d-tiles"></div>
    <div class="section-title">History
      <span class="right range" id="d-range">
        ${[[5, '5m'], [15, '15m'], [30, '30m'], [60, '1h']].map(([m, l]) => `<button data-min="${m}" class="${S.range === m * 60e3 ? 'on' : ''}">${l}</button>`).join('')}
      </span></div>
    <div class="grid charts" id="d-charts">
      ${CHARTS.map((c) => `<div class="card chart-card" id="cc-${c.id}" hidden><h3>${c.title}<span class="right legend" id="lg-${c.id}"></span></h3><canvas id="cv-${c.id}"></canvas></div>`).join('')}
    </div>
    <div id="d-cpu"></div>
    <div id="d-gpu"></div>
    <div class="section-title">Memory &amp; Storage</div>
    <div class="grid two" id="d-store"></div>
    <section id="s-drives" hidden>
      <div class="section-title">Drives <span class="count" id="drive-count"></span></div>
      <div class="card table-wrap" id="d-drives"></div>
    </section>
    <div class="section-title">Network</div>
    <div class="card table-wrap" id="d-net"></div>
    <section id="s-docker" hidden>
      <div class="section-title">Docker containers <span class="count" id="docker-count"></span>
        <span class="right"><input class="search" id="docker-q" placeholder="Filter containers…" value="${esc(S.filter.docker)}"></span></div>
      <div class="card table-wrap" id="d-docker"></div>
    </section>
    <section id="s-pve" hidden>
      <div class="section-title">Proxmox guests <span class="count" id="pve-count"></span></div>
      <div class="card table-wrap" id="d-pve"></div>
    </section>
    <section id="s-sensors">
      <div class="section-title">Sensors <span class="count" id="sensor-count"></span>
        <span class="right row"><button class="btn sm" id="chips-toggle">Collapse all</button><input class="search" id="sensor-q" placeholder="Filter sensors…" value="${esc(S.filter.sensors)}"></span></div>
      <div class="sensors-grid" id="d-sensors"></div>
    </section>`;
  S.charts = CHARTS.map((c) => ({ def: c, chart: new LineChart($('#cv-' + c.id), c.series, c.opts) }));
  $('#d-range').addEventListener('click', (e) => {
    const b = e.target.closest('button'); if (!b) return;
    S.range = +b.dataset.min * 60e3; localStorage.setItem('range', S.range);
    $$('#d-range button').forEach((x) => x.classList.toggle('on', x === b));
    drawCharts();
  });
  $('#docker-q').addEventListener('input', (e) => { S.filter.docker = e.target.value; renderDocker(); });
  $('#sensor-q').addEventListener('input', (e) => { S.filter.sensors = e.target.value; renderSensors(); });
  $('#chips-toggle').addEventListener('click', () => {
    const chips = $$('#d-sensors details');
    const anyOpen = chips.some((d) => d.open);
    chips.forEach((d) => { S.closedChips[d.dataset.chip] = anyOpen; });
    localStorage.setItem('closedChips', JSON.stringify(S.closedChips));
    renderSensors();
  });
}
view.addEventListener('click', (e) => onSortClick(e));

function onSortClick(e) {
  const th = e.target.closest('th[data-sort]'); if (!th) return;
  const [tbl, k] = th.dataset.sort.split(':');
  const s = S.sort[tbl];
  if (s.k === k) s.d = -s.d; else { s.k = k; s.d = ['name', 'vmid', 'state', 'status', 'type'].includes(k) ? 1 : -1; }
  tbl === 'docker' ? renderDocker() : renderPve();
}
view.addEventListener('toggle', (e) => {
  const d = e.target;
  if (d.tagName === 'DETAILS' && d.dataset.chip) {
    S.closedChips[d.dataset.chip] = !d.open;
    localStorage.setItem('closedChips', JSON.stringify(S.closedChips));
  }
}, true);

function renderDetail() {
  const D = S.detail; if (!D) return;
  if (!$('#d-head')) mountDetail();
  const st = D.stats, n = D.node;
  const h = st?.host || {};
  $('#d-head').innerHTML = `<div class="node-head">
    <span class="dot ${D.online ? 'on' : 'off'}" style="width:12px;height:12px"></span>
    <h1>${esc(n.name)}</h1>
    <div class="meta">
      <span>${esc(n.address)}</span>
      ${hostOf(n) ? `<span class="vm-tag">VM${n.vmid ? ' ' + n.vmid : ''} on <a href="#/node/${hostOf(n).id}">${esc(hostOf(n).name)}</a></span>` : ''}
      ${guestsOf(n.id).length ? `<span>${guestsOf(n.id).length} VM${guestsOf(n.id).length > 1 ? 's' : ''} with Nazgûl</span>` : ''}
      ${st ? `<span>${esc(osName(h))} · ${esc(h.arch)}</span><span>Kernel ${esc(h.kernel)}</span><span>Up ${fmtUptime(h.uptime)}</span><span>${h.procs} processes</span><span>Nazgûl v${esc(st.version)}${outdated(st.version) ? ` · <a href="#" data-action="update" style="color:var(--warn)">update to v${esc(S.cfg.version)}</a>` : ''}</span>` : ''}
      <span>${D.online ? D.latencyMs + ' ms' : '<span class="hot">offline</span> · last seen ' + ago(D.lastSeen)}</span>
    </div>
    <div class="actions"><button class="btn sm" data-action="edit">Edit</button><button class="btn sm danger" data-action="remove">Remove</button></div>
  </div>`;
  const notes = [...(st?.notes || [])];
  const nodeAlerts = alertsFor(D.node.id).map((x) => `<div class="notes bad">⚠ ${esc(ALERT_TITLE[x.kind] || x.kind)}: ${esc(x.detail)} <span class="dim">· since ${ago(x.since)}</span></div>`).join('');
  if (!D.online && D.error) notes.unshift(D.error);
  $('#d-notes').innerHTML = nodeAlerts + notes.map((x) => `<div class="notes">${esc(x)}</div>`).join('');
  if (!st) { $('#d-tiles').innerHTML = ''; return; }

  const g = st.gpus?.[0];
  const diskR = st.diskIO?.reduce((a, d) => a + d.readBps, 0) || 0, diskW = st.diskIO?.reduce((a, d) => a + d.writeBps, 0) || 0;
  const tile = (label, value, sub = '', cls = '') => `<div class="card stat"><div class="label">${label}</div><div class="value ${cls}">${value}</div><div class="sub">${sub}</div></div>`;
  $('#d-tiles').innerHTML = [
    tile('CPU', fmtPct(st.cpu.usage), `${st.cpu.cores}C / ${st.cpu.threads}T${st.cpu.load ? ' · load ' + st.cpu.load[0].toFixed(2) : ''}`),
    isNum(cpuTempOf(D.node, st.host, st.cpu.tempC)) ? tile('CPU temp', fmtTemp(st.cpu.tempC), fmtMHz(st.cpu.freqMHz), tempCls(st.cpu.tempC)) : tile('CPU clock', fmtMHz(st.cpu.freqMHz), 'average'),
    wallFor(D.node.id) ? tile('Wall power', fmtW(wallFor(D.node.id).w), `today ${fmtKWh(wallFor(D.node.id).today)} · month ${fmtKWh(wallFor(D.node.id).month)}`, 'wall') : '',
    isNum(st.cpu.powerW) ? tile('CPU power', fmtW(st.cpu.powerW), 'package') : '',
    tile('Memory', fmtPct(st.memory.usedPercent), `${fmtBytes(st.memory.used)} / ${fmtBytes(st.memory.total)}`),
    g ? tile('GPU', fmtPct(g.usage), [isNum(g.tempC) ? `<span class="${tempCls(g.tempC)}">${fmtTemp(g.tempC)}</span>` : '', isNum(g.powerW) ? fmtW(g.powerW) : ''].filter(Boolean).join(' · ')) : '',
    tile('Network', fmtRate(st.netTotal.rxBps), '↑ ' + fmtRate(st.netTotal.txBps)),
    tile('Disk I/O', fmtRate(diskR), 'write ' + fmtRate(diskW)),
  ].join('');

  drawCharts();
  renderCPU(st); renderGPU(st); renderStorage(st); renderDrives(st); renderNet(st); renderDocker(); renderPve(); renderSensors();
}

function drawCharts() {
  const last = S.hist[S.hist.length - 1] || {};
  for (const { def, chart } of S.charts) {
    const card = $('#cc-' + def.id);
    const has = chart.hasData(S.hist);
    card.hidden = !has;
    if (!has) continue;
    $('#lg-' + def.id).innerHTML = def.series.filter((s) => S.hist.some((p) => isNum(p[s.key])))
      .map((s) => `<span><i style="background:var(${s.color})"></i>${s.label} <b>${isNum(last[s.key]) ? def.opts.fmt(last[s.key]) : '—'}</b></span>`).join('');
    chart.setData(S.hist, S.range);
  }
}

function renderCPU(st) {
  const c = st.cpu;
  const cores = (c.perCore || []).map((u, i) => {
    const f = c.perCoreFreq?.[i];
    return `<div class="core"><div class="t"><span>#${i}</span><b>${Math.round(u)}%</b></div>${bar(u)}${f ? `<div class="f">${fmtMHz(f)}</div>` : ''}</div>`;
  }).join('');
  $('#d-cpu').innerHTML = `<div class="section-title">Processor</div>
    <div class="card"><h3>${esc(c.model || 'CPU')}<span class="right muted">${c.cores} cores · ${c.threads} threads · ${fmtMHz(c.freqMHz)}${c.load ? ' · load ' + c.load.map((x) => x.toFixed(2)).join(' ') : ''}</span></h3>
    <div class="cores">${cores}</div></div>`;
}

function renderGPU(st) {
  if (!st.gpus?.length) { $('#d-gpu').innerHTML = ''; return; }
  const m = (label, value, pct, cls) => `<div class="metric"><div class="top"><span>${label}</span><b>${value}</b></div>${pct != null ? bar(pct, cls) : ''}</div>`;
  $('#d-gpu').innerHTML = `<div class="section-title">Graphics</div><div class="grid gpus">` + st.gpus.map((g) => {
    const memPct = g.memTotal ? (g.memUsed / g.memTotal) * 100 : null;
    const pwrPct = g.powerLimitW ? (g.powerW / g.powerLimitW) * 100 : null;
    return `<div class="card gpu-card"><div class="gpu-name">${esc(g.name)} <span class="badge">${esc(g.vendor)}</span></div>
      <div class="metric-rows">
        ${m('Load', fmtPct(g.usage), g.usage ?? null, 'purple')}
        ${g.memTotal ? m('VRAM', `${fmtBytes(g.memUsed)} / ${fmtBytes(g.memTotal)}`, memPct, 'purple') : ''}
        ${g.powerW != null ? m('Power', fmtW(g.powerW) + (g.powerLimitW ? ' / ' + fmtW(g.powerLimitW) : ''), pwrPct) : ''}
        <div class="kv">${kvRows([
          ['Temp', g.tempC, fmtTemp, tempCls(g.tempC)],
          ['Hot spot', g.hotspotC, fmtTemp, tempCls(g.hotspotC)],
          ['Core clock', g.coreClockMHz, fmtMHz],
          ['Mem clock', g.memClockMHz, fmtMHz],
          ['Fan', g.fanPercent, (v) => fmtPct(v, 0)],
        ])}
        </div>
      </div></div>`;
  }).join('') + '</div>';
}

function renderStorage(st) {
  const m = st.memory;
  const mem = `<div class="card"><h3>Memory</h3><div class="metric-rows">
    <div class="metric"><div class="top"><span>RAM</span><b>${fmtBytes(m.used)} / ${fmtBytes(m.total)} (${fmtPct(m.usedPercent)})</b></div>${bar(m.usedPercent, 'blue')}</div>
    <div class="metric"><div class="top"><span>Available</span><b>${fmtBytes(m.available)}</b></div></div>
    ${m.swapTotal ? `<div class="metric"><div class="top"><span>Swap</span><b>${fmtBytes(m.swapUsed)} / ${fmtBytes(m.swapTotal)}</b></div>${bar((m.swapUsed / m.swapTotal) * 100, 'purple')}</div>` : ''}
  </div></div>`;
  const parts = (st.disks || []).map((d) => `<div class="disk-row"><div class="top"><span><b>${esc(d.mount)}</b> <span class="dim">${esc(d.device)} · ${esc(d.fstype)}</span></span><span><b>${fmtBytes(d.used)}</b> / ${fmtBytes(d.total)} · ${fmtPct(d.usedPercent, 0)}</span></div>${bar(d.usedPercent)}</div>`).join('');
  const io = (st.diskIO || []).map((d) => `<tr><td>${esc(d.name)}</td><td class="n">${fmtRate(d.readBps)}</td><td class="n">${fmtRate(d.writeBps)}</td><td class="n ${tempCls(d.tempC)}">${fmtTemp(d.tempC)}</td></tr>`).join('');
  const mapped = new Set((st.diskIO || []).filter((d) => d.tempC != null).map((d) => d.name));
  const extraTemps = (st.diskTemps || []).filter((t) => ![...mapped].some((n) => n.startsWith(t.name)));
  const temps = extraTemps.map((t) => `<tr><td>${esc(t.name)}</td><td class="n ${tempCls(t.tempC)}">${fmtTemp(t.tempC)}</td></tr>`).join('');
  $('#d-store').innerHTML = mem + `<div class="card"><h3>Volumes</h3>${parts || '<div class="dim">No volumes</div>'}</div>`
    + (io ? `<div class="card table-wrap"><h3>Disk activity</h3><table><thead><tr><th>Disk</th><th class="n">Read</th><th class="n">Write</th><th class="n">Temp</th></tr></thead><tbody>${io}</tbody></table></div>` : '')
    + (temps ? `<div class="card table-wrap"><h3>Drive temperatures</h3><table><thead><tr><th>Drive</th><th class="n">Temp</th></tr></thead><tbody>${temps}</tbody></table></div>` : '');
}

function fmtHours(h) {
  if (!isNum(h)) return '—';
  const y = h / 8766;
  return `${h.toLocaleString()} h <span class="sub-text">${y >= 1 ? y.toFixed(1) + ' y' : Math.round(h / 24) + ' d'}</span>`;
}
const num = (v) => (isNum(v) ? v.toLocaleString() : '—');
const warnNum = (v) => (isNum(v) ? `<span class="${v > 0 ? 'hot' : ''}">${v.toLocaleString()}</span>` : '—');
function renderDrives(st) {
  const ds = st.drives || [];
  $('#s-drives').hidden = !ds.length;
  if (!ds.length) return;
  const bad = ds.filter((d) => d.health === 'FAILED').length;
  $('#drive-count').textContent = `${ds.length} drives · ${bad ? bad + ' failing' : 'all healthy'} · SMART refreshed every 60s`;
  $('#d-drives').innerHTML = `<table><thead><tr><th>Drive</th><th>Type</th><th class="n">Capacity</th><th>Health</th><th class="n">Temp</th><th class="n">Power-on</th><th class="n">Cycles</th>
    <th class="n" title="Reallocated / pending / uncorrectable sectors (HDD/SATA SSD) or media errors (NVMe)">Bad sectors</th><th class="n">Wear</th><th class="n">Written</th><th class="n">Unsafe off</th></tr></thead><tbody>
    ${ds.map((d) => {
      const bads = d.kind === 'NVMe' ? warnNum(d.mediaErrors) : [d.reallocated, d.pending, d.uncorrectable].some(isNum) ? [d.reallocated, d.pending, d.uncorrectable].map(warnNum).join(' / ') : '—';
      return `<tr>
        <td><div class="chip-name">${esc(d.name)}</div><div class="sub-text">${esc(d.model || '')}${d.serial ? ' · ' + esc(d.serial) : ''}</div></td>
        <td>${d.kind ? `<span class="badge">${esc(d.kind)}${d.rpm ? ' ' + d.rpm + ' rpm' : ''}</span>` : '—'}</td>
        <td class="n">${d.capacity ? fmtBytes(d.capacity) : '—'}</td>
        <td>${d.standby ? '<span class="dim">💤 standby</span>' : d.health ? `<span class="health ${d.health === 'PASSED' ? 'ok' : 'bad'}">${d.health === 'PASSED' ? '✓ Healthy' : '✗ FAILING'}</span>` : '—'}</td>
        <td class="n ${tempCls(d.tempC)}">${fmtTemp(d.tempC)}</td>
        <td class="n">${fmtHours(d.powerOnHours)}</td>
        <td class="n">${num(d.powerCycles)}</td>
        <td class="n">${bads}</td>
        <td class="n">${isNum(d.percentUsed) ? `<span class="${d.percentUsed >= 80 ? 'hot' : d.percentUsed >= 50 ? 'warm' : ''}">${d.percentUsed}%</span>` : '—'}</td>
        <td class="n">${isNum(d.dataWritten) ? fmtBytes(d.dataWritten) : '—'}</td>
        <td class="n">${num(d.unsafeShutdowns)}</td></tr>`;
    }).join('')}</tbody></table>`;
}

function renderNet(st) {
  const rows = (st.net || []).map((n) => `<tr>
    <td><b>${esc(n.name)}</b> ${n.virtual ? '<span class="badge">virtual</span>' : ''}</td>
    <td class="sub-text">${esc((n.addrs || []).map((a) => a.split('/')[0]).filter((a) => !a.startsWith('fe80')).join(', '))}</td>
    <td class="n">${fmtRate(n.rxBps)}</td><td class="n">${fmtRate(n.txBps)}</td>
    <td class="n dim">${fmtBytes(n.rxTotal)}</td><td class="n dim">${fmtBytes(n.txTotal)}</td></tr>`).join('');
  $('#d-net').innerHTML = `<table><thead><tr><th>Interface</th><th>Addresses</th><th class="n">↓ Rate</th><th class="n">↑ Rate</th><th class="n">↓ Total</th><th class="n">↑ Total</th></tr></thead><tbody>${rows}</tbody></table>`;
}

function sortRows(rows, s, getters) {
  const g = getters[s.k] || ((r) => r[s.k]);
  return rows.sort((a, b) => {
    const x = g(a), y = g(b);
    return (typeof x === 'string' ? x.localeCompare(y) : (x ?? -1) - (y ?? -1)) * s.d;
  });
}
const th = (tbl, k, label, num) => {
  const s = S.sort[tbl];
  return `<th data-sort="${tbl}:${k}" class="${num ? 'n' : ''}">${label}${s.k === k ? ` <span class="arrow">${s.d > 0 ? '▲' : '▼'}</span>` : ''}</th>`;
};

function renderDocker() {
  const dk = S.detail?.stats?.docker;
  $('#s-docker').hidden = !dk;
  if (!dk) return;
  const q = S.filter.docker.toLowerCase();
  let rows = (dk.containers || []).filter((c) => !q || c.name.toLowerCase().includes(q) || c.image.toLowerCase().includes(q));
  rows = sortRows(rows, S.sort.docker, { net: (c) => c.netRxBps + c.netTxBps, io: (c) => c.blkReadBps + c.blkWriteBps, mem: (c) => c.memUsed });
  const run = (dk.containers || []).filter((c) => c.state === 'running').length;
  $('#docker-count').textContent = `${run} running · ${(dk.containers || []).length} total`;
  $('#d-docker').innerHTML = (dk.error ? `<div class="notes">${esc(dk.error)}</div>` : '') + `<table><thead><tr>
    ${th('docker', 'name', 'Container')}${th('docker', 'state', 'State')}${th('docker', 'cpu', 'CPU', 1)}${th('docker', 'mem', 'Memory')}${th('docker', 'net', 'Net ↓ / ↑', 1)}${th('docker', 'io', 'Block R / W', 1)}
  </tr></thead><tbody>${rows.map((c) => {
    const running = c.state === 'running';
    const mp = c.memLimit ? (c.memUsed / c.memLimit) * 100 : 0;
    return `<tr>
      <td><div class="chip-name">${esc(c.name)}</div><div class="sub-text">${esc(c.image)}</div></td>
      <td><span class="state"><span class="dot ${running ? 'on' : 'off'}"></span>${esc(c.status || c.state)}</span></td>
      <td class="n">${running ? fmtPct(c.cpu) : '—'}</td>
      <td>${running ? `${bar(mp, 'blue')}<span class="num">${fmtBytes(c.memUsed)}</span>` : '—'}</td>
      <td class="n">${running ? fmtRate(c.netRxBps) + ' / ' + fmtRate(c.netTxBps) : '—'}</td>
      <td class="n">${running ? fmtRate(c.blkReadBps) + ' / ' + fmtRate(c.blkWriteBps) : '—'}</td></tr>`;
  }).join('')}</tbody></table>`;
}

function renderPve() {
  const px = S.detail?.stats?.proxmox;
  $('#s-pve').hidden = !px;
  if (!px) return;
  const guests = px.guests || [];
  const rows = sortRows(guests.slice(), S.sort.pve, { mem: (g) => g.mem, disk: (g) => g.disk, net: (g) => g.netInBps + g.netOutBps, io: (g) => g.diskReadBps + g.diskWriteBps });
  $('#pve-count').textContent = `${guests.filter((g) => g.status === 'running').length} running · ${guests.length} total · node ${px.node}`;
  $('#d-pve').innerHTML = (px.error ? `<div class="notes">${esc(px.error)}</div>` : '') + `<table><thead><tr>
    ${th('pve', 'vmid', 'ID')}${th('pve', 'name', 'Name')}${th('pve', 'type', 'Type')}${th('pve', 'status', 'Status')}${th('pve', 'cpu', 'CPU')}${th('pve', 'mem', 'Memory')}${th('pve', 'disk', 'Disk', 1)}${th('pve', 'net', 'Net in / out', 1)}${th('pve', 'io', 'Disk R / W', 1)}${th('pve', 'uptime', 'Uptime', 1)}
  </tr></thead><tbody>${rows.map((g) => {
    const on = g.status === 'running';
    const mp = g.maxmem ? (g.mem / g.maxmem) * 100 : 0;
    return `<tr>
      <td class="num">${g.vmid}</td>
      <td class="chip-name">${(() => {
        const linked = S.nodes.find((x) => x.parentId === S.detail.node.id && x.vmid === g.vmid);
        return linked ? `<a href="#/node/${linked.id}" title="Open its Nazgûl">${esc(g.name)}</a> <span class="badge accent">Nazgûl</span>` : esc(g.name);
      })()}</td>
      <td><span class="badge">${g.type === 'lxc' ? 'LXC' : 'VM'}</span></td>
      <td><span class="state"><span class="dot ${on ? 'on' : 'off'}"></span>${esc(g.status)}</span></td>
      <td>${on ? `${bar(g.cpu)}<span class="num">${fmtPct(g.cpu)}</span> <span class="sub-text">of ${g.maxcpu}</span>` : '—'}</td>
      <td>${on ? `${bar(mp, 'blue')}<span class="num">${fmtBytes(g.mem)} / ${fmtBytes(g.maxmem)}</span>` : `<span class="dim">${fmtBytes(g.maxmem)}</span>`}</td>
      <td class="n">${g.disk ? fmtBytes(g.disk) + ' / ' : ''}${fmtBytes(g.maxdisk)}</td>
      <td class="n">${on ? fmtRate(g.netInBps) + ' / ' + fmtRate(g.netOutBps) : '—'}</td>
      <td class="n">${on ? fmtRate(g.diskReadBps) + ' / ' + fmtRate(g.diskWriteBps) : '—'}</td>
      <td class="n">${on ? fmtUptime(g.uptime) : '—'}</td></tr>`;
  }).join('')}</tbody></table>`;
}

const TYPE_ORDER = ['temp', 'clock', 'power', 'voltage', 'current', 'fan', 'load', 'data', 'other'];
const TYPE_NAME = { temp: 'Temperatures', clock: 'Clocks', power: 'Powers', voltage: 'Voltages', current: 'Currents', fan: 'Fans', load: 'Utilization', data: 'Data', other: 'Other' };
function fmtSensor(v, type, unit) {
  if (!isNum(v)) return '—';
  const d = { temp: 1, voltage: 3, power: 1, clock: 0, fan: 0, load: 1, current: 2, data: 1 }[type] ?? 2;
  return `${v.toFixed(d)} ${esc(unit || '')}`.trim(); // unit comes from the agent: escape it
}
function renderSensors() {
  const st = S.detail?.stats; if (!st) return;
  const q = S.filter.sensors.toLowerCase();
  const mm = S.detail.minmax || {};
  const chips = new Map();
  const vm = isVM(S.detail.node, st.host);
  for (const s of st.sensors || []) {
    if (vm && s.type === 'temp' && /cpu|core|k10|zen|acpi|thermal|soc|package/i.test(s.chip + ' ' + s.label)) continue;
    if (q && !s.chip.toLowerCase().includes(q) && !s.label.toLowerCase().includes(q)) continue;
    if (!chips.has(s.chip)) chips.set(s.chip, []);
    chips.get(s.chip).push(s);
  }
  $('#sensor-count').textContent = `${(st.sensors || []).length} readings`;
  if (!chips.size) { $('#d-sensors').innerHTML = `<div class="card dim">No sensors reported${q ? ' matching filter' : ''}.</div>`; return; }
  let h = '';
  for (const [chip, list] of chips) {
    const byType = TYPE_ORDER.map((t) => [t, list.filter((s) => (TYPE_ORDER.includes(s.type) ? s.type : 'other') === t)]).filter(([, l]) => l.length);
    h += `<details class="card sensor-chip" data-chip="${esc(chip)}" ${S.closedChips[chip] ? '' : 'open'}>
      <summary><span class="chev">▶</span><span class="chip-name">${esc(chip)}</span><span class="cnt">${list.length}</span></summary>
      <table><thead><tr><th>Sensor</th><th class="n">Value</th><th class="n">Min</th><th class="n">Max</th></tr></thead><tbody>`;
    for (const [t, l] of byType) {
      h += `<tr class="type-row"><td colspan="4">${TYPE_NAME[t]}</td></tr>`;
      for (const s of l) {
        const k = mm[`${s.chip}|${s.type}|${s.label}`] || {};
        const cls = s.type === 'temp' ? tempCls(s.value) : '';
        h += `<tr><td>${esc(s.label)}</td><td class="n ${cls}"><b>${fmtSensor(s.value, s.type, s.unit)}</b></td><td class="n dim">${fmtSensor(k.min, s.type, s.unit)}</td><td class="n dim">${fmtSensor(k.max, s.type, s.unit)}</td></tr>`;
      }
    }
    h += '</tbody></table></details>';
  }
  $('#d-sensors').innerHTML = h;
}

/* ---------------- modals ---------------- */
function openModal(title, body) {
  $('#modal-title').textContent = title;
  $('#modal-body').innerHTML = body;
  $('#modal').hidden = false;
}
function closeModal() { $('#modal').hidden = true; }
$('#modal').addEventListener('click', (e) => { if (e.target.id === 'modal' || e.target.closest('[data-close]')) closeModal(); });
document.addEventListener('keydown', (e) => { if (e.key === 'Escape') closeModal(); });
$('#modal-body').addEventListener('click', (e) => {
  const b = e.target.closest('.copy'); if (!b) return;
  const text = b.parentElement.querySelector('span').textContent;
  (navigator.clipboard ? navigator.clipboard.writeText(text) : Promise.reject()).then(
    () => { b.textContent = 'Copied'; setTimeout(() => (b.textContent = 'Copy'), 1500); },
    () => { const r = document.createRange(); r.selectNodeContents(b.parentElement.querySelector('span')); getSelection().removeAllRanges(); getSelection().addRange(r); toast('Press Ctrl+C to copy'); });
});

function cmds(url, token) {
  return {
    nix: `curl -fsSL ${url}/install.sh | sudo sh -s -- --token ${token}`,
    win: `& ([scriptblock]::Create((irm ${url}/install.ps1))) -Token ${token}`,
    unix: `curl -fsSL ${url}/uninstall.sh | sudo sh`,
    unwin: `irm ${url}/uninstall.ps1 | iex`,
    docker: `sudo docker run -d --name nazgul --restart unless-stopped --privileged --network host --pid host -v /:/host:ro -v /var/run/docker.sock:/var/run/docker.sock -e NAZGUL_HOST_ROOT=/host -e HOST_ETC=/host/etc -e NAZGUL_TOKEN=${token} alpine:3.20 sh -c "wget -qO- ${url}/docker-entry.sh | sh"`,
    compose: `services:
  nazgul:
    image: alpine:3.20
    container_name: nazgul
    restart: unless-stopped
    privileged: true
    network_mode: host
    pid: host
    environment:
      - NAZGUL_HOST_ROOT=/host
      - HOST_ETC=/host/etc
      - NAZGUL_TOKEN=${token}
    volumes:
      - /:/host:ro
      - /var/run/docker.sock:/var/run/docker.sock
    command: sh -c "wget -qO- ${url}/docker-entry.sh | sh"`,
    undocker: `sudo docker rm -f nazgul`,
    upnix: `curl -fsSL ${url}/update.sh | sudo sh`,
    upwin: `irm ${url}/update.ps1 | iex`,
    updocker: `sudo docker restart nazgul`,
  };
}
const codeBox = (txt) => `<div class="code"><span>${esc(txt)}</span><button class="btn sm copy">Copy</button></div>`;

function installSection(withUninstall) {
  const url = localStorage.getItem('sauronUrl') || S.cfg.url;
  const local = /\/\/(localhost|127\.|\[::1\])/.test(url);
  const render = () => {
    const u = $('#sauron-url').value.replace(/\/+$/, '');
    localStorage.setItem('sauronUrl', u);
    const c = cmds(u, S.cfg.token);
    $('#cmd-nix').innerHTML = codeBox(c.nix);
    $('#cmd-win').innerHTML = codeBox(c.win);
    $('#cmd-docker').innerHTML = codeBox(c.docker);
    $('#cmd-compose').innerHTML = codeBox(c.compose);
    if (withUninstall) {
      $('#cmd-unix').innerHTML = codeBox(c.unix); $('#cmd-unwin').innerHTML = codeBox(c.unwin); $('#cmd-undocker').innerHTML = codeBox(c.undocker);
      $('#cmd-upnix').innerHTML = codeBox(c.upnix); $('#cmd-upwin').innerHTML = codeBox(c.upwin); $('#cmd-updocker').innerHTML = codeBox(c.updocker);
    }
  };
  setTimeout(() => { $('#sauron-url').addEventListener('input', render); render(); });
  return `<div class="field"><label>Sauron address the Nazgûl will use (e.g. its Tailscale IP)</label><input id="sauron-url" value="${esc(url)}"></div>
    ${local ? '<div class="notes">You are browsing Sauron via localhost — replace it with an address other machines can reach (e.g. its Tailscale IP).</div>' : ''}
    <div class="help"><p><b>Linux / macOS</b> — run in a terminal:</p></div><div id="cmd-nix"></div>
    <div class="help" style="margin-top:12px"><p><b>Windows</b> — run in an <i>Administrator</i> PowerShell:</p></div><div id="cmd-win"></div>
    <div class="help" style="margin-top:12px"><p><b>Synology / NAS / any Docker host</b> — run over SSH (includes drive health via SMART):</p></div><div id="cmd-docker"></div>
    <details class="help" style="margin-top:8px"><summary style="cursor:pointer">…or paste this into Synology Container Manager → Project → Create (docker-compose)</summary><div id="cmd-compose" style="margin-top:8px"></div></details>
    <div class="help" style="margin-top:10px"><p>The agent installs as a boot-time service (systemd / launchd / Windows Service), listens on port 9877, and registers itself here automatically using its Tailscale IP when available.</p></div>
    ${withUninstall ? `<hr class="sep" id="update-cmds">${updateHelp()}<hr class="sep"><div class="help"><p><b>Uninstall</b> — Linux / macOS:</p></div><div id="cmd-unix"></div><div class="help" style="margin-top:10px"><p>Windows (Administrator PowerShell):</p></div><div id="cmd-unwin"></div><div class="help" style="margin-top:10px"><p>Docker / Synology:</p></div><div id="cmd-undocker"></div>` : ''}`;
}

const updateHelp = () => `<div class="help"><p><b>Update</b> a Nazgûl to this Sauron's version (v${esc(S.cfg.version)}). Keeps its token and port. Linux / macOS:</p></div><div id="cmd-upnix"></div>
  <div class="help" style="margin-top:10px"><p>Windows (Administrator PowerShell):</p></div><div id="cmd-upwin"></div>
  <div class="help" style="margin-top:10px"><p>Docker / Synology (re-downloads the agent on start):</p></div><div id="cmd-updocker"></div>`;

window.openUpdate = () => { openSettings('general'); setTimeout(() => $('#update-cmds')?.scrollIntoView({ behavior: 'smooth' }), 50); };

function openAdd() {
  openModal('Summon a Nazgûl', `${installSection(false)}
    <hr class="sep">
    <div class="help"><p><b>Already installed?</b> Add it by address:</p></div>
    <div class="row"><div class="field" style="flex:1"><label>Name</label><input id="add-name" placeholder="gaming-pc"></div>
      <div class="field" style="flex:1.4"><label>Address (IP or IP:port)</label><input id="add-addr" placeholder="tailscale-ip or tailscale-ip:9877"></div></div>
    <div class="row end"><button class="btn" data-close>Cancel</button><button class="btn primary" id="add-go">Add</button></div>`);
  $('#add-go').onclick = async () => {
    try {
      const n = await api('/api/nodes', { method: 'POST', body: JSON.stringify({ name: $('#add-name').value, address: $('#add-addr').value }) });
      closeModal(); toast('Nazgûl added'); location.hash = '#/node/' + n.id;
    } catch (e) { toast(e.message); }
  };
}
window.openAdd = openAdd;

function accountSection() {
  const on = S.session?.authEnabled;
  setTimeout(() => {
    $('#acct-save').onclick = async () => {
      const u = $('#acct-user').value.trim(), p1 = $('#acct-pass').value, p2 = $('#acct-pass2').value;
      if (p1 !== p2) return toast('New passwords do not match');
      if (!on && p1.length < 8) return toast('Password must be at least 8 characters');
      try {
        await api('/api/account', { method: 'PUT', body: JSON.stringify({ username: u, newPassword: p1, currentPassword: $('#acct-cur')?.value || '' }) });
        S.session = await api('/api/session');
        renderAuthUI();
        toast(on ? 'Login updated · other browsers were signed out' : 'Login enabled');
        openSettings();
      } catch (e) { toast(e.message); }
    };
    const off = $('#acct-off');
    if (off) off.onclick = async () => {
      if (!confirm('Turn off the login? Anyone who can reach Sauron will see the dashboard and the agent token.')) return;
      try {
        await api('/api/account', { method: 'PUT', body: JSON.stringify({ disable: true, currentPassword: $('#acct-cur').value }) });
        S.session = await api('/api/session'); renderAuthUI(); toast('Login turned off'); openSettings();
      } catch (e) { toast(e.message); }
    };
  });
  return `<div class="help"><p><b>Login</b></p></div>
    ${on ? `<div class="acct-status"><span class="dot on"></span>Login is on · signed in as <b>${esc(S.session.user)}</b></div>`
         : `<div class="notes">Login is off: anyone who can reach this page sees the dashboard and the agent token. Set a username and password to require sign-in.</div>`}
    <div class="row"><div class="field" style="flex:1"><label>Username</label><input id="acct-user" autocomplete="username" value="${esc(on ? S.session.user : 'admin')}"></div></div>
    <div class="row">
      <div class="field" style="flex:1"><label>${on ? 'New password (leave blank to keep)' : 'Password (min 8 characters)'}</label><input id="acct-pass" type="password" autocomplete="new-password"></div>
      <div class="field" style="flex:1"><label>Confirm ${on ? 'new ' : ''}password</label><input id="acct-pass2" type="password" autocomplete="new-password"></div>
    </div>
    ${on ? `<div class="field"><label>Current password (required to change anything)</label><input id="acct-cur" type="password" autocomplete="current-password"></div>` : ''}
    <div class="row end">${on ? '<button class="btn danger" id="acct-off">Turn off login</button>' : ''}<button class="btn primary" id="acct-save">${on ? 'Save login' : 'Enable login'}</button></div>
    <div class="help"><p class="dim">The password is stored only as a salted PBKDF2-SHA256 hash (600,000 rounds) in Sauron's data folder. Sign-ins use a secure HttpOnly cookie, and repeated wrong passwords lock that IP out for a while.</p></div>`;
}

function renderAuthUI() {
  $('#btn-logout').hidden = !S.session?.authEnabled;
}
$('#btn-logout').onclick = async () => {
  await fetch('/api/logout', { method: 'POST' }).catch(() => {});
  location.replace('/login');
};

function wallTotals() {
  const on = (S.plugs || []).filter((p) => p.online && isNum(p.powerW));
  if (!on.length) return null;
  return { n: on.length, w: on.reduce((a, p) => a + p.powerW, 0), today: on.reduce((a, p) => a + (p.todayWh || 0), 0) };
}

// Sort items by a saved list of ids; unknown items keep their order at the end.
function sortBy(items, order) {
  const pos = new Map((order || []).map((id, i) => [id, i]));
  const key = (t, i) => (pos.has(t.id) ? pos.get(t.id) : 1e6 + i);
  return items.map((t, i) => [t, key(t, i)]).sort((a, b) => a[1] - b[1]).map(([t]) => t);
}

// One tile per plug, sharing the row (1 = full width … 4 per row), with a live power graph.
function plugTiles() {
  const ps = sortBy(S.plugs || [], activeLayout().plugs);
  if (!ps.length) return '';
  const nodeName = (id) => S.nodes.find((n) => n.id === id)?.name;
  return `<div class="plug-tiles" data-sort-group="plugs">${ps.map((p) => {
    const val = !p.online ? '<span class="dim">offline</span>' : p.on === false ? '<span class="dim">off</span>' : `${isNum(p.powerW) ? Math.round(p.powerW) : '—'}<small>W</small>`;
    const sub = p.online ? [isNum(p.todayWh) && `today ${fmtKWh(p.todayWh)}`, isNum(p.monthWh) && `month ${fmtKWh(p.monthWh)}`].filter(Boolean).join(' · ') : esc(p.error || 'connecting…');
    return `<div class="card plug-tile ${p.online ? '' : 'offline'}" data-sort-item="${p.id}" title="${esc((p.model ? p.model + ' · ' : '') + p.host)}">
      <div class="pt-text">
        <div class="label"><span class="dot ${p.online ? (p.on === false ? '' : 'on') : 'off'}"></span>⚡ ${esc(p.name)}${nodeName(p.nodeId) ? ` <span class="dim">→ ${esc(nodeName(p.nodeId))}</span>` : ''}</div>
        <div class="value wall">${val}</div>
        <div class="sub">${sub}</div>
      </div>
      <canvas class="pt-spark" id="pspark-${p.id}"></canvas>
    </div>`;
  }).join('')}</div>`;
}

function plugsSection() {
  const info = S.plugInfo || { configured: false, plugs: [] };
  const nodeOpts = (sel) => `<option value="">— not linked —</option>` + S.nodes.map((n) => `<option value="${n.id}" ${n.id === sel ? 'selected' : ''}>${esc(n.name)}</option>`).join('');
  setTimeout(() => {
    const reload = async () => { S.plugInfo = await api('/api/plugs'); S.plugs = S.plugInfo.plugs; openSettings(); setTimeout(() => $('#plugs-sec')?.scrollIntoView(), 30); };
    $('#tapo-save').onclick = async () => {
      try {
        await api('/api/plugs/account', { method: 'PUT', body: JSON.stringify({ email: $('#tapo-email').value, password: $('#tapo-pass').value }) });
        toast('Tapo account saved'); reload();
      } catch (e) { toast(e.message); }
    };
    $('#plug-add').onclick = async () => {
      try {
        await api('/api/plugs', { method: 'POST', body: JSON.stringify({ name: $('#plug-name').value, host: $('#plug-host').value, nodeId: $('#plug-node').value }) });
        toast('Plug added'); reload();
      } catch (e) { toast(e.message); }
    };
    $$('[data-plug-node]').forEach((sel) => sel.onchange = async () => {
      const p = info.plugs.find((x) => x.id === sel.dataset.plugNode);
      await api('/api/plugs/' + p.id, { method: 'PUT', body: JSON.stringify({ name: p.name, nodeId: sel.value }) }).catch((e) => toast(e.message));
      toast('Saved');
    });
    $$('[data-plug-del]').forEach((b) => b.onclick = async () => {
      if (!confirm('Remove this plug from Sauron?')) return;
      await api('/api/plugs/' + b.dataset.plugDel, { method: 'DELETE' }).catch((e) => toast(e.message));
      reload();
    });
  });
  return `<div class="help" id="plugs-sec"><p><b>Power plugs (Tapo P110 / P115)</b> — show each machine's power at the wall.</p></div>
    ${info.configured ? `<div class="acct-status"><span class="dot on"></span>Tapo account: <b>${esc(info.email)}</b></div>` : '<div class="notes">Enter the email and password of the Tapo app account the plugs are set up with. Sauron talks to the plugs directly on your network (no cloud) and stores only a hash derived from them, never the password.</div>'}
    <div class="row"><div class="field" style="flex:1"><label>Tapo account email</label><input id="tapo-email" autocomplete="off" value="${esc(info.email || '')}"></div>
      <div class="field" style="flex:1"><label>Tapo password${info.configured ? ' (re-enter to change)' : ''}</label><input id="tapo-pass" type="password" autocomplete="off"></div></div>
    <div class="row end"><button class="btn" id="tapo-save">${info.configured ? 'Update account' : 'Save account'}</button></div>
    ${info.plugs.length ? `<div class="table-wrap"><table><thead><tr><th>Plug</th><th>Status</th><th>Machine</th><th></th></tr></thead><tbody>
      ${info.plugs.map((p) => `<tr><td><div class="chip-name">${esc(p.name)}</div><div class="sub-text">${esc(p.host)}${p.model ? ' · ' + esc(p.model) : ''}</div></td>
        <td>${p.online ? `<span class="cool">● ${fmtW(p.powerW)}</span>` : `<span class="hot" style="white-space:normal">${esc(p.error || 'connecting…')}</span>`}</td>
        <td><select class="search" style="width:auto" data-plug-node="${p.id}">${nodeOpts(p.nodeId)}</select></td>
        <td><button class="btn sm danger" data-plug-del="${p.id}">Remove</button></td></tr>`).join('')}
    </tbody></table></div>` : ''}
    <div class="row" style="margin-top:10px"><div class="field" style="flex:1"><label>Plug name</label><input id="plug-name" placeholder="Rack plug"></div>
      <div class="field" style="flex:1"><label>Plug IP address</label><input id="plug-host" placeholder="plug's LAN IP"></div>
      <div class="field" style="flex:1"><label>Machine it powers</label><select class="search" style="width:100%;padding:9px 12px" id="plug-node">${nodeOpts('')}</select></div></div>
    <div class="row end"><button class="btn primary" id="plug-add">Add plug</button></div>
    <div class="help"><p class="dim">Tips: give each plug a fixed IP in your router. If a plug says "login rejected", open the Tapo app → Me → Third-Party Services and turn on <b>Third-Party Compatibility</b>.</p></div>`;
}

/* ---------------- alerts ---------------- */
const ALERT_TITLE = {
  'cpu-temp': 'CPU temperature', 'gpu-temp': 'GPU temperature', 'ssd-temp': 'SSD temperature', 'hdd-temp': 'HDD temperature',
  'drive-failed': 'Drive failing', 'bad-sectors': 'Bad sectors', 'media-errors': 'NVMe media errors', 'ssd-wear': 'SSD wear', offline: 'Machine offline',
};
const alertsFor = (nodeId) => (S.alertInfo?.active || []).filter((a) => a.nodeId === nodeId);

function alertBanner() {
  const act = S.alertInfo?.active || [];
  if (!act.length) return '';
  return `<div class="alert-banner">
    <div class="ab-head"><b>⚠ ${act.length} active alert${act.length > 1 ? 's' : ''}</b>
      <div class="ab-actions"><a href="#" data-action="alerts">Notification settings</a>
        <button class="btn sm ok" data-action="ackAlerts" title="Hide these alerts. You'll be alerted again if one clears and comes back, or gets worse.">✓ It's all good</button></div></div>
    ${act.map((a) => `<div class="ab-row"><a href="#/node/${esc(a.nodeId)}"><b>${esc(a.node)}</b></a><span>${esc(ALERT_TITLE[a.kind] || a.kind)}</span><span class="muted">${esc(a.detail)}</span><span class="dim">${ago(a.since)}</span></div>`).join('')}
  </div>`;
}

async function ackAlerts() {
  const keys = (S.alertInfo?.active || []).map((a) => a.key);
  if (!keys.length) return;
  try {
    await api('/api/alerts/ack', { method: 'POST', body: JSON.stringify({ keys }) });
    S.alertInfo = await api('/api/alerts');
    if (S.route.page === 'overview') renderOverview();
    toast("Marked all good. You'll hear again if anything gets worse.");
  } catch (e) { toast(e.message); }
}

function notifySection() {
  const A = S.alertInfo || { config: {}, active: [], history: [] };
  const c = A.config || {};
  const num = (id, label, v, unit, max) => `<div class="field" style="flex:1;min-width:120px"><label>${label}</label><div class="unit-input"><input id="${id}" type="number" min="0" max="${max}" step="1" value="${isNum(v) ? v : 0}"><span>${unit}</span></div></div>`;
  const val = (id) => $('#' + id).value.trim();
  const form = () => ({
    emailEnabled: $('#al-on').checked, smtpHost: val('al-host'), smtpPort: +val('al-port') || 0, smtpSecurity: val('al-sec'),
    smtpUser: val('al-user'), smtpPass: $('#al-pass').value, from: val('al-from'), to: val('al-to'),
    cpuTempC: +val('al-cpu'), gpuTempC: +val('al-gpu'), ssdTempC: +val('al-ssd'), hddTempC: +val('al-hdd'),
    wearPct: +val('al-wear'), offlineMin: +val('al-off'), driveCheck: $('#al-drive').checked,
  });
  const save = async () => {
    await api('/api/alerts/config', { method: 'PUT', body: JSON.stringify(form()) });
    S.alertInfo = await api('/api/alerts');
    $('#al-pass').value = '';
    $('#al-pass').placeholder = S.alertInfo.hasPassword ? 'saved (leave blank to keep)' : 'app password';
  };
  setTimeout(() => {
    $('#al-save').onclick = async () => { try { await save(); toast('Notification settings saved'); } catch (e) { toast(e.message); } };
    $('#al-test').onclick = async (e) => {
      const b = e.currentTarget; b.disabled = true; b.textContent = 'Sending…';
      try { await save(); await api('/api/alerts/test', { method: 'POST' }); toast('Test email sent — check your inbox'); }
      catch (err) { toast('Test failed: ' + err.message); }
      finally { b.disabled = false; b.textContent = 'Save & send test email'; }
    };
    $('#al-sec').onchange = () => {
      const p = $('#al-port');
      if ($('#al-sec').value === 'tls' && p.value === '587') p.value = 465;
      if ($('#al-sec').value === 'starttls' && p.value === '465') p.value = 587;
    };
  });
  const hist = (A.history || []).slice(0, 8);
  return `<div class="help"><p><b>Email alerts</b> — Sauron checks every reading and emails you when something crosses a limit, then again when it's back to normal. One email per batch; it lists only the problems that happened.</p></div>
    <div class="acct-status">${c.emailEnabled ? '<span class="dot on"></span>Email alerts are on' : '<span class="dot"></span>Email alerts are off (alerts still show on the dashboard)'}
      ${A.lastSent ? `<span class="dim">· last sent ${ago(A.lastSent)}</span>` : ''}</div>
    ${A.lastError ? `<div class="notes bad">Last email failed: ${esc(A.lastError)}</div>` : ''}
    <label class="check"><input type="checkbox" id="al-on" ${c.emailEnabled ? 'checked' : ''}> Send alert emails</label>
    <div class="row wrap">
      <div class="field" style="flex:2;min-width:200px"><label>SMTP server</label><input id="al-host" placeholder="smtp.gmail.com" value="${esc(c.smtpHost || '')}"></div>
      <div class="field" style="flex:1;min-width:90px"><label>Port</label><input id="al-port" type="number" min="1" max="65535" value="${c.smtpPort || 587}"></div>
      <div class="field" style="flex:1;min-width:150px"><label>Security</label><select class="search" style="width:100%;padding:9px 12px" id="al-sec">
        <option value="starttls" ${c.smtpSecurity !== 'tls' && c.smtpSecurity !== 'none' ? 'selected' : ''}>STARTTLS (587)</option>
        <option value="tls" ${c.smtpSecurity === 'tls' ? 'selected' : ''}>SSL/TLS (465)</option>
        <option value="none" ${c.smtpSecurity === 'none' ? 'selected' : ''}>None (local relay)</option></select></div>
    </div>
    <div class="row wrap">
      <div class="field" style="flex:1;min-width:200px"><label>Username</label><input id="al-user" autocomplete="off" placeholder="you@example.com" value="${esc(c.smtpUser || '')}"></div>
      <div class="field" style="flex:1;min-width:200px"><label>Password</label><input id="al-pass" type="password" autocomplete="new-password" placeholder="${A.hasPassword ? 'saved (leave blank to keep)' : 'app password'}"></div>
    </div>
    <div class="row wrap">
      <div class="field" style="flex:1;min-width:200px"><label>From</label><input id="al-from" placeholder="Sauron &lt;you@example.com&gt;" value="${esc(c.from || '')}"></div>
      <div class="field" style="flex:1;min-width:200px"><label>Send to (comma-separated)</label><input id="al-to" placeholder="you@example.com" value="${esc(c.to || '')}"></div>
    </div>
    <div class="help"><p class="dim">Gmail: server <b>smtp.gmail.com</b>, port 587, STARTTLS, your Gmail address as username, and an <b>app password</b> (Google Account → Security → App passwords), not your normal password. The password is kept only on the Sauron server and is never shown again.</p></div>
    <hr class="sep">
    <div class="help"><p><b>Alert when…</b> <span class="dim">(0 turns a check off; temperatures must hold for 2 readings)</span></p></div>
    <div class="row wrap">
      ${num('al-cpu', 'CPU above', c.cpuTempC, '°C', 150)}${num('al-gpu', 'GPU above', c.gpuTempC, '°C', 150)}
      ${num('al-ssd', 'SSD / NVMe above', c.ssdTempC, '°C', 150)}${num('al-hdd', 'HDD above', c.hddTempC, '°C', 150)}
    </div>
    <div class="row wrap">
      ${num('al-wear', 'SSD life used over', c.wearPct, '%', 100)}${num('al-off', 'Machine offline for', c.offlineMin, 'min', 10080)}
    </div>
    <label class="check"><input type="checkbox" id="al-drive" ${c.driveCheck !== false ? 'checked' : ''}> Drive health: failing drives, bad sectors (reallocated, pending, uncorrectable) and NVMe media errors</label>
    <div class="row end" style="margin-top:12px"><button class="btn" id="al-test">Save &amp; send test email</button><button class="btn primary" id="al-save">Save</button></div>
    ${hist.length ? `<hr class="sep"><div class="help"><p><b>Recent alerts</b></p></div>
      ${hist.map((a) => { const ok = a.resolved || a.acked; return `<div class="hist-row"><span class="${ok ? 'cool' : 'hot'}">${ok ? '✓' : '⚠'}</span><b>${esc(a.node)}</b><span>${esc(ALERT_TITLE[a.kind] || a.kind)}${a.resolved ? ' resolved' : a.acked ? ' marked all good' : ''}</span><span class="muted">${a.resolved ? '' : esc(a.detail)}</span><span class="dim">${ago(a.at)}</span></div>`; }).join('')}` : ''}`;
}

function openSettings(tab = S.settingsTab || 'general') {
  S.settingsTab = tab;
  openModal('Settings', `<div class="range settings-tabs">
      <button data-tab="general" class="${tab === 'general' ? 'on' : ''}">General</button>
      <button data-tab="notify" class="${tab === 'notify' ? 'on' : ''}">Notifications${(S.alertInfo?.active || []).length ? ` <span class="tab-count">${S.alertInfo.active.length}</span>` : ''}</button>
    </div>
    <div data-pane="notify" ${tab === 'notify' ? '' : 'hidden'}>${notifySection()}</div>
    <div data-pane="general" ${tab === 'general' ? '' : 'hidden'}>
    ${accountSection()}<hr class="sep">${plugsSection()}<hr class="sep">${installSection(true)}<hr class="sep">
    <div class="help"><p><b>Agent token</b> — shared secret every Nazgûl must present. Set <code>TOKEN</code> in docker-compose to choose your own.</p></div>
    ${codeBox(S.cfg.token)}
    <div class="help" style="margin-top:12px"><p class="dim">Sauron v${esc(S.cfg.version)} · refreshing every ${S.cfg.pollMs / 1000}s (change it top-right) · ${S.cfg.historyMin || 60} min of history</p></div>
    </div>`);
  // Switch tabs without re-rendering, so anything typed in the other tab is kept.
  $$('.settings-tabs [data-tab]').forEach((b) => (b.onclick = () => {
    S.settingsTab = b.dataset.tab;
    $$('.settings-tabs [data-tab]').forEach((x) => x.classList.toggle('on', x === b));
    $$('[data-pane]').forEach((p) => (p.hidden = p.dataset.pane !== b.dataset.tab));
  }));
}

// Proxmox guests of a host, fetched from its latest stats.
async function guestList(hostId) {
  if (!hostId) return [];
  try { return (await api('/api/nodes/' + hostId)).stats?.proxmox?.guests || []; } catch { return []; }
}

// Find a Proxmox guest whose name matches this node's name or hostname.
async function suggestHost(n, hostname) {
  const names = [n.name, hostname].filter(Boolean).map((x) => x.toLowerCase());
  for (const h of S.nodes.filter((x) => x.id !== n.id && !x.parentId && x.proxmox)) {
    const g = (await guestList(h.id)).find((g) => names.includes((g.name || '').toLowerCase()));
    if (g) return { hostId: h.id, vmid: g.vmid };
  }
  return null;
}

window.openEdit = async () => {
  const n = S.detail?.node; if (!n) return;
  const hosts = S.nodes.filter((x) => x.id !== n.id && !x.parentId && !guestsOf(n.id).length);
  openModal('Edit Nazgûl', `<div class="field"><label>Name</label><input id="ed-name" value="${esc(n.name)}"></div>
    <div class="field"><label>Address</label><input id="ed-addr" value="${esc(n.address)}"></div>
    <div class="row">
      <div class="field" style="flex:1"><label>Runs on</label><select class="search" style="width:100%;padding:9px 12px" id="ed-parent">
        <option value="">— its own physical machine —</option>${hosts.map((h) => `<option value="${h.id}">${esc(h.name)}</option>`).join('')}</select></div>
      <div class="field" style="flex:1"><label>Proxmox VM / container</label><select class="search" style="width:100%;padding:9px 12px" id="ed-vmid"><option value="0">— not specified —</option></select></div>
    </div>
    <div class="help" id="ed-hint"><p class="dim">Set "Runs on" for a Nazgûl inside a VM, so its RAM, CPU and network aren't counted twice in the overview totals.</p></div>
    <div class="row end"><button class="btn" data-close>Cancel</button><button class="btn primary" id="ed-go">Save</button></div>`);
  const fillVMs = async (hostId, sel) => {
    const gs = await guestList(hostId);
    // Keep a saved VM ID even if the host isn't reporting it right now (offline, no Proxmox data).
    if (sel && !gs.some((g) => g.vmid === sel)) gs.unshift({ vmid: sel, name: 'not seen right now', type: 'qemu' });
    $('#ed-vmid').innerHTML = '<option value="0">— not specified —</option>' + gs.map((g) => `<option value="${g.vmid}" ${g.vmid === sel ? 'selected' : ''}>${g.vmid} · ${esc(g.name)} (${g.type === 'lxc' ? 'LXC' : 'VM'})</option>`).join('');
  };
  $('#ed-parent').onchange = () => fillVMs($('#ed-parent').value, 0);
  if (n.parentId) {
    $('#ed-parent').value = n.parentId;
    fillVMs(n.parentId, n.vmid);
  } else if (hosts.length) {
    const s = await suggestHost(n, S.detail?.stats?.host?.hostname);
    if (s && $('#ed-parent')) {
      $('#ed-parent').value = s.hostId;
      await fillVMs(s.hostId, s.vmid);
      $('#ed-hint').innerHTML = `<div class="notes">Looks like VM ${s.vmid} on ${esc(S.nodes.find((x) => x.id === s.hostId).name)} (matched by name). Save to link it, or choose "its own physical machine".</div>`;
    }
  }
  $('#ed-go').onclick = async () => {
    try {
      await api('/api/nodes/' + n.id, { method: 'PUT', body: JSON.stringify({ name: $('#ed-name').value, address: $('#ed-addr').value, parentId: $('#ed-parent').value, vmid: +$('#ed-vmid').value }) });
      closeModal(); toast('Saved'); S.hist = []; S.lastT = 0; tick();
    } catch (e) { toast(e.message); }
  };
};
window.removeNode = async () => {
  const n = S.detail?.node; if (!n) return;
  if (!confirm(`Remove "${n.name}" from Sauron?\n\n(This doesn't uninstall the agent on that machine.)`)) return;
  await api('/api/nodes/' + n.id, { method: 'DELETE' }).catch((e) => toast(e.message));
  location.hash = '#/';
};

/* ---------------- edit layout ---------------- */
const ICON_EDIT = '<svg viewBox="0 0 24 24" width="18" height="18"><path fill="currentColor" d="M3 17.25V21h3.75L17.8 9.94l-3.75-3.75L3 17.25ZM20.7 7.04a1 1 0 0 0 0-1.41l-2.33-2.34a1 1 0 0 0-1.41 0l-1.83 1.83 3.75 3.75 1.82-1.83Z"/></svg>';
const ICON_DONE = '<svg viewBox="0 0 24 24" width="18" height="18"><path fill="currentColor" d="M9 16.17 4.83 12l-1.42 1.41L9 19 21 7l-1.41-1.41L9 16.17Z"/></svg>';
function setEditButton() {
  const b = $('#btn-edit');
  b.innerHTML = S.editing ? ICON_DONE : ICON_EDIT;
  b.classList.toggle('active', S.editing);
  b.title = S.editing ? 'Save layout' : 'Rearrange the overview';
  document.body.classList.toggle('editing', S.editing);
}
// While editing, the arrangement on screen is a draft; every redraw uses it,
// so nothing (a resize, a refresh) can put tiles back before you save.
const activeLayout = () => (S.editing && S.draft ? S.draft : { summary: S.layout.summary, plugs: S.layout.plugs, nodes: null });
function captureDraft() {
  if (!S.draft) return;
  for (const g of ['summary', 'plugs', 'nodes']) {
    const shown = domOrder(g);
    if (shown.length) S.draft[g] = merged(shown, S.draft[g]);
  }
}
function stopEditing() {
  S.editing = false; S.draft = null; setEditButton();
  if (S.route.page === 'overview') renderOverview();
}
const domOrder = (group) => $$(`[data-sort-group="${group}"] > [data-sort-item]`).map((e) => e.dataset.sortItem);
// New order for what's on screen, keeping ids that aren't shown right now at the end.
const merged = (shown, prev) => [...shown, ...(prev || []).filter((id) => !shown.includes(id))];

async function saveLayout() {
  captureDraft();
  const d = S.draft || {};
  const layout = { summary: merged(domOrder('summary'), d.summary || S.layout.summary), plugs: merged(domOrder('plugs'), d.plugs || S.layout.plugs) };
  const nodes = merged(domOrder('nodes'), d.nodes || S.nodes.map((n) => n.id));
  try {
    S.layout = await api('/api/layout', { method: 'PUT', body: JSON.stringify(layout) });
    await api('/api/nodes/order', { method: 'POST', body: JSON.stringify(nodes) });
    S.nodes.sort((a, b) => nodes.indexOf(a.id) - nodes.indexOf(b.id));
    renderTabs();
    toast('Layout saved');
  } catch (e) { toast('Could not save layout: ' + e.message); }
}

$('#btn-edit').onclick = async () => {
  if (!S.editing) {
    if (S.route.page !== 'overview') location.hash = '#/';
    S.editing = true;
    S.draft = { summary: S.layout.summary || [], plugs: S.layout.plugs || [], nodes: S.nodes.map((n) => n.id) };
    setEditButton(); renderOverview();
    return;
  }
  await saveLayout();
  stopEditing();
};
document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && S.editing && $('#modal').hidden) stopEditing(); });
window.addEventListener('hashchange', () => { if (S.editing && S.route.page !== 'overview') stopEditing(); });

// Pointer-based drag (works with mouse and touch): items swap within their own section.
let drag = null;
view.addEventListener('pointerdown', (e) => {
  if (!S.editing || e.button > 0) return;
  const item = e.target.closest('[data-sort-item]');
  if (!item || !item.parentElement?.dataset.sortGroup) return;
  e.preventDefault();
  drag = { item, group: item.parentElement };
  item.classList.add('dragging');
  item.setPointerCapture(e.pointerId);
});
view.addEventListener('pointermove', (e) => {
  if (!drag) return;
  const over = document.elementFromPoint(e.clientX, e.clientY)?.closest('[data-sort-item]');
  if (!over || over === drag.item || over.parentElement !== drag.group) return;
  const items = [...drag.group.children];
  if (items.indexOf(drag.item) < items.indexOf(over)) over.after(drag.item); else over.before(drag.item);
  captureDraft();
});
const endDrag = () => { if (drag) { drag.item.classList.remove('dragging'); drag = null; } };
view.addEventListener('pointerup', endDrag);
view.addEventListener('pointercancel', endDrag);
// While editing, cards are drag handles, not links.
view.addEventListener('click', (e) => { if (S.editing && e.target.closest('[data-sort-item]')) e.preventDefault(); }, true);
view.addEventListener('dragstart', (e) => { if (S.editing) e.preventDefault(); });
setEditButton();

$('#btn-add').onclick = openAdd;
// Buttons inside rendered HTML use data-action instead of inline onclick, so the
// page can run under a strict Content-Security-Policy (no inline script at all).
const ACTIONS = { alerts: () => openSettings('notify'), ackAlerts: () => ackAlerts(), add: () => openAdd(), update: () => openUpdate(), edit: () => openEdit(), remove: () => removeNode() };
document.addEventListener('click', (e) => {
  const el = e.target.closest('[data-action]');
  if (!el || !ACTIONS[el.dataset.action]) return;
  e.preventDefault();
  ACTIONS[el.dataset.action]();
});
$('#btn-settings').onclick = openSettings;

/* ---------------- polling ---------------- */
// Don't rebuild the page while a mouse button is held: replacing the element
// between mousedown and mouseup swallows the click (noticeable at 0.5s refresh).
let pointerHeld = false;
addEventListener('pointerdown', () => { pointerHeld = true; }, true);
addEventListener('pointerup', () => setTimeout(() => { pointerHeld = false; }, 0), true);
addEventListener('pointercancel', () => { pointerHeld = false; }, true);

async function tick() {
  if (S.busy || pointerHeld) return;
  S.busy = true;
  try {
    [S.nodes, S.plugInfo, S.alertInfo] = await Promise.all([api('/api/overview'), api('/api/plugs').catch(() => null), api('/api/alerts').catch(() => null)]);
    S.plugs = S.plugInfo?.plugs || [];
    renderTabs();
    if (S.route.page === 'overview') {
      if (!S.editing) renderOverview(); // freeze the layout while it's being rearranged
    } else {
      const id = S.route.id;
      const d = await api(`/api/nodes/${id}?since=${S.lastT}`);
      if (S.route.page !== 'node' || S.route.id !== id) return;
      if (isVM(d.node, d.stats?.host)) d.history.forEach((p) => delete p.ct);
      S.hist.push(...d.history);
      if (d.history.length) S.lastT = d.history[d.history.length - 1].t;
      const cut = Date.now() - 65 * 60e3;
      while (S.hist.length && S.hist[0].t < cut) S.hist.shift();
      S.detail = d;
      renderDetail();
    }
  } catch (e) {
    if (S.route.page === 'node' && /not found/i.test(e.message)) location.hash = '#/';
    console.warn(e);
  } finally {
    S.busy = false;
  }
}

window.addEventListener('resize', () => {
  if (S.route.page === 'node') drawCharts();
  else if (S.editing) drawOverviewSparks(); // don't rebuild (and drop a drag in progress) while arranging
  else renderOverview();
});

(async function init() {
  S.range = +localStorage.getItem('range') || S.range;
  S.session = await api('/api/session').catch(() => ({ authEnabled: false }));
  S.layout = await api('/api/layout').catch(() => ({}));
  renderAuthUI();
  S.cfg = await api('/api/config').catch(() => ({ url: location.origin, token: '?', pollMs: 2000, version: '?' }));
  S.route = parseRoute();
  mount();
  $('#refresh').value = String(S.cfg.pollMs);
  $('#refresh').addEventListener('change', async (e) => {
    try {
      const r = await api('/api/settings', { method: 'PUT', body: JSON.stringify({ pollMs: +e.target.value }) });
      S.cfg.pollMs = r.pollMs;
      toast(`Refreshing every ${r.pollMs / 1000}s`);
      schedule();
    } catch (err) { toast(err.message); }
  });
  await tick();
  schedule();
})();

function schedule() {
  clearInterval(S.timer);
  S.timer = setInterval(() => { if (!document.hidden) tick(); }, S.cfg.pollMs || 2000);
}
