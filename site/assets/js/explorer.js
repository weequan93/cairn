/* ==========================================================================
   产品页的"日志控制台"交互演示
   数据是脚本生成的示例数据(固定种子,每次打开都一样),仅用于展示交互:
   关键词搜索与高亮、级别筛选、时间直方图、点击行查看详情抽屉。
   ========================================================================== */
(() => {
  'use strict';
  const $ = (s, r = document) => r.querySelector(s);
  const rowsEl = $('#explorer-rows');
  if (!rowsEl) return;

  const histEl = $('#explorer-hist');
  const countEl = $('#explorer-count');
  const searchEl = $('#explorer-search');
  const levelsEl = $('#explorer-levels');
  const drawer = $('#log-drawer');

  /* ---- 固定种子的伪随机数,保证示例数据稳定 ---- */
  let seed = 20261214;
  const rnd = () => { seed = (seed * 1664525 + 1013904223) % 4294967296; return seed / 4294967296; };
  const pick = (arr) => arr[Math.floor(rnd() * arr.length)];
  const hex = (n) => Array.from({ length: n }, () => '0123456789abcdef'[Math.floor(rnd() * 16)]).join('');

  const T = {
    normal: [
      ['api-gateway', 'INFO', () => `POST /v1/checkout 200 ${100 + Math.floor(rnd() * 90)}ms`],
      ['api-gateway', 'INFO', () => `GET /v1/cart 200 ${20 + Math.floor(rnd() * 40)}ms`],
      ['payments', 'INFO', () => `charge created id=ch_${hex(6)}`],
      ['worker', 'INFO', () => 'job email.send done'],
      ['worker', 'DEBUG', () => 'poll queue=default size=3'],
      ['auth', 'INFO', () => `token refreshed user=u_${100 + Math.floor(rnd() * 800)}`],
      ['auth', 'WARN', () => `rate limit near for ip 10.0.2.${Math.floor(rnd() * 250)}`],
      ['worker', 'WARN', () => 'retrying job email.send attempt=3']
    ],
    burst: [
      ['payments', 'ERROR', () => 'connect timeout to postgres-primary after 5000ms'],
      ['payments', 'ERROR', () => 'connect timeout to postgres-primary after 5000ms'],
      ['payments', 'WARN', () => `connection pool wait ${1800 + Math.floor(rnd() * 900)}ms`],
      ['api-gateway', 'ERROR', () => 'POST /v1/checkout 500 upstream error'],
      ['payments', 'ERROR', () => `retry exhausted for charge ch_${hex(6)}`],
      ['api-gateway', 'WARN', () => `slow upstream payments ${1500 + Math.floor(rnd() * 600)}ms`]
    ]
  };

  const BASE = 14 * 3600 + 7 * 60;       // 14:07:00
  const SPAN = 15 * 60;                   // 15 分钟
  const fmt = (s) => [Math.floor(s / 3600), Math.floor(s / 60) % 60, s % 60].map((n) => String(n).padStart(2, '0')).join(':');

  const logs = [];
  for (let i = 0; i < 72; i++) {
    const off = Math.min(SPAN - 1, Math.round(i * (SPAN / 72) + rnd() * 8));
    const inBurst = off > 300 && off < 480;
    const [svc, lvl, msg] = pick(inBurst && rnd() < 0.7 ? T.burst : T.normal);
    const trace = hex(16);
    logs.push({
      off, ts: BASE + off, time: fmt(BASE + off), svc, lvl, msg: msg(),
      attrs: {
        trace_id: trace, host: `${svc}-${hex(4)}`, region: 'ap-east-1',
        'http.status': lvl === 'ERROR' ? 500 : 200, duration_ms: 20 + Math.floor(rnd() * 400), retry: lvl === 'WARN' && rnd() < 0.4
      }
    });
  }
  logs.sort((a, b) => b.off - a.off);   // 最新的在最上面

  const state = { q: '', levels: new Set(['ERROR', 'WARN', 'INFO', 'DEBUG']) };
  const esc = (s) => s.replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]));
  const escRe = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const filtered = () => logs.filter((l) => state.levels.has(l.lvl) && (!state.q || (l.msg + ' ' + l.svc).toLowerCase().includes(state.q.toLowerCase())));

  function renderHist(list) {
    const N = 30; const buckets = Array.from({ length: N }, () => ({ n: 0, err: false }));
    list.forEach((l) => { const b = buckets[Math.min(N - 1, Math.floor(l.off / (SPAN / N)))]; b.n++; if (l.lvl === 'ERROR') b.err = true; });
    const max = Math.max(1, ...buckets.map((b) => b.n));
    histEl.innerHTML = buckets.map((b) => `<i class="${b.err ? 'has-err' : ''}" style="--h:${Math.max(6, (b.n / max) * 100)}%" title="${b.n} 条"></i>`).join('');
  }

  function render() {
    const list = filtered();
    renderHist(list);
    countEl.textContent = `显示 ${list.length} / ${logs.length} 条`;
    if (!list.length) {
      rowsEl.innerHTML = '<div class="explorer__empty">没有匹配的日志。<br><button class="btn btn--ghost btn--sm" type="button" data-explorer-reset style="margin-top:var(--space-3)">清除筛选</button></div>';
      return;
    }
    const re = state.q ? new RegExp(`(${escRe(esc(state.q))})`, 'ig') : null;
    rowsEl.innerHTML = list.map((l, i) => {
      const msg = re ? esc(l.msg).replace(re, '<mark>$1</mark>') : esc(l.msg);
      return `<button class="log-row" type="button" role="listitem" data-idx="${logs.indexOf(l)}" style="--i:${Math.min(i, 16)}">
        <span class="log-row__time">${l.time}</span><span class="lvl lvl--${l.lvl}">${l.lvl}</span><span class="log-row__svc">${l.svc}</span><span class="log-row__msg">${msg}</span></button>`;
    }).join('');
  }

  /* ---- 事件 ---- */
  let timer;
  searchEl.addEventListener('input', () => { clearTimeout(timer); timer = setTimeout(() => { state.q = searchEl.value.trim(); render(); }, 90); });
  levelsEl.addEventListener('click', (e) => {
    const chip = e.target.closest('[data-level]'); if (!chip) return;
    const on = chip.getAttribute('aria-pressed') !== 'true';
    chip.setAttribute('aria-pressed', String(on));
    on ? state.levels.add(chip.dataset.level) : state.levels.delete(chip.dataset.level);
    render();
  });
  document.addEventListener('click', (e) => {
    if (e.target.closest('[data-explorer-reset]')) {
      state.q = ''; searchEl.value = ''; state.levels = new Set(['ERROR', 'WARN', 'INFO', 'DEBUG']);
      levelsEl.querySelectorAll('[data-level]').forEach((c) => c.setAttribute('aria-pressed', 'true')); render();
    }
  });

  /* ---- 详情抽屉 ---- */
  const jsonHtml = (v, ind = 0) => {
    const pad = '  '.repeat(ind);
    if (v && typeof v === 'object') {
      const ent = Object.entries(v);
      return '{\n' + ent.map(([k, x], i) => `${pad}  <span class="k">"${esc(k)}"</span>: ${jsonHtml(x, ind + 1)}${i < ent.length - 1 ? ',' : ''}`).join('\n') + `\n${pad}}`;
    }
    if (typeof v === 'string') return `<span class="s">"${esc(v)}"</span>`;
    if (typeof v === 'boolean') return `<span class="b">${v}</span>`;
    return `<span class="n">${v}</span>`;
  };
  let lastFocus;
  function openDrawer(l, trigger) {
    lastFocus = trigger;
    const badge = $('#drawer-level');
    badge.textContent = l.lvl;
    badge.className = 'badge ' + ({ ERROR: 'badge--danger', WARN: 'badge--warning', INFO: 'badge--success', DEBUG: '' }[l.lvl]);
    $('#drawer-msg').textContent = l.msg;
    $('#drawer-kv').innerHTML = `<dt>时间</dt><dd>2026-12-14 ${l.time}</dd><dt>服务</dt><dd>${esc(l.svc)}</dd><dt>trace_id</dt><dd>${l.attrs.trace_id}</dd>`;
    $('#drawer-json').innerHTML = jsonHtml(l.attrs);
    $('#drawer-sql').textContent = `SELECT *\nFROM logs\nWHERE trace_id = '${l.attrs.trace_id}'\n  AND ts BETWEEN '2026-12-14 ${fmt(l.ts - 60)}' AND '2026-12-14 ${fmt(l.ts + 60)}'\nORDER BY ts;`;
    drawer.classList.add('is-open'); drawer.setAttribute('aria-hidden', 'false');
    setTimeout(() => $('[data-drawer-close].icon-btn', drawer).focus({ preventScroll: true }), 80);
  }
  function closeDrawer() {
    drawer.classList.remove('is-open'); drawer.setAttribute('aria-hidden', 'true');
    if (lastFocus && lastFocus.focus) lastFocus.focus({ preventScroll: true });
  }
  rowsEl.addEventListener('click', (e) => { const r = e.target.closest('.log-row'); if (r) openDrawer(logs[+r.dataset.idx], r); });
  drawer.addEventListener('click', (e) => { if (e.target.closest('[data-drawer-close]')) closeDrawer(); });
  document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && drawer.classList.contains('is-open')) closeDrawer(); });

  render();
})();
