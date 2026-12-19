/* 日志检索控制台 */
(() => {
  'use strict';
  const { $, esc, num, bytes, clock, stamp, skeletonRows } = CairnApp;
  const SERVICES = CairnDemo.services(), PAGE = 100;
  const params = new URLSearchParams(location.search);
  const state = { q: '', range: 86400000, levels: new Set(['ERROR', 'WARN', 'INFO', 'DEBUG']), services: new Set(params.get('service') ? [params.get('service')] : []), custom: null, limit: PAGE, rows: [], total: 0, anchor: Date.now() };
  if (params.get('level')) state.levels = new Set([params.get('level')]);
  const list = $('#lg-list'), hist = $('#lg-hist'), stats = $('#lg-stats'), pager = $('#lg-pager'), drawer = $('#lg-drawer');
  let seq = 0, closeDrawer;

  /* 初始 UI 状态 */
  $('#lg-levels').querySelectorAll('[data-level]').forEach((c) => c.setAttribute('aria-pressed', String(state.levels.has(c.dataset.level))));
  $('#lg-services').innerHTML = SERVICES.map((s) => `<button class="chip" type="button" data-svc="${esc(s)}" aria-pressed="${state.services.has(s)}">${esc(s)}</button>`).join('');

  const range = () => state.custom || { from: state.anchor - state.range, to: state.anchor };
  async function run(resetLimit = true) {
    if (resetLimit) state.limit = PAGE; const my = ++seq;
    if (!state.rows.length) list.innerHTML = skeletonRows(6);
    const { from, to } = range();
    const r = await CairnDemo.searchLogs({ from, to, q: state.q, levels: [...state.levels], services: [...state.services], limit: state.limit });
    if (my !== seq) return; // 丢弃过期响应
    if (r.error) { list.innerHTML = `<div class="empty"><h3>${esc(r.error.message)}</h3><p>${esc(r.error.hint)}</p></div>`; return; }
    state.rows = r.rows; state.total = r.total; state.sql = r.sql; renderAll(r);
  }
  function renderAll(r) {
    const hmax = Math.max(1, ...r.hist.map((b) => b.n));
    hist.innerHTML = r.hist.map((b, i) => {
      const label = `${stamp(b.from)} · ${b.n} 条${b.err ? '，含错误' : ''}`;
      return `<button type="button" data-i="${i}" tabindex="${i ? -1 : 0}" title="${label}" aria-label="${label}">
        <i class="${b.err ? 'has-err' : ''}" style="--h:${Math.max(4, b.n / hmax * 100)}%"></i></button>`;
    }).join('');
    hist._buckets = r.hist;
    stats.innerHTML = `<span><strong>${num(r.total)}</strong> 条匹配</span><span>扫描 <strong>${bytes(r.scanned_bytes)}</strong></span><span>耗时 <strong>${r.took_ms} ms</strong></span><span>${stamp(range().from)} → ${stamp(range().to)}</span>`;
    $('#lg-clear-sel').hidden = !state.custom;
    if (!r.rows.length) { list.innerHTML = `<div class="empty"><h3>没有匹配的日志</h3><p>试试放宽时间范围、取消级别筛选,或换一个关键词。</p><button class="btn btn--secondary btn--sm" type="button" data-reset>清除所有筛选</button></div>`; pager.innerHTML = ''; return; }
    const re = state.q ? new RegExp('(' + esc(state.q).replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + ')', 'ig') : null;
    list.innerHTML = r.rows.map((l, i) => `<button class="log-row" type="button" data-i="${i}"><span class="log-row__time">${clock(l.ts)}</span><span class="lvl lvl--${l.lvl}">${l.lvl}</span><span class="log-row__svc">${esc(l.svc)}</span><span class="log-row__msg">${re ? esc(l.msg).replace(re, '<mark>$1</mark>') : esc(l.msg)}</span></button>`).join('');
    pager.innerHTML = `<span>显示 ${num(r.rows.length)} / ${num(r.total)} 条</span>${r.rows.length < r.total ? '<button class="btn btn--secondary btn--sm" type="button" data-more>加载更多</button>' : '<span>已到末尾</span>'}`;
  }

  /* ---------- 控件 ---------- */
  $('#lg-q').addEventListener('input', (e) => { state.q = e.target.value.trim(); run(); });
  $('#lg-range').addEventListener('click', (e) => { const b = e.target.closest('[data-ms]'); if (!b) return; state.range = +b.dataset.ms; state.custom = null; state.anchor = Date.now(); $('#lg-range').querySelectorAll('button').forEach((x) => x.setAttribute('aria-pressed', String(x === b))); run(); });
  $('#lg-levels').addEventListener('click', (e) => { const c = e.target.closest('[data-level]'); if (!c) return; const on = c.getAttribute('aria-pressed') !== 'true'; c.setAttribute('aria-pressed', String(on)); on ? state.levels.add(c.dataset.level) : state.levels.delete(c.dataset.level); run(); });
  $('#lg-services').addEventListener('click', (e) => { const c = e.target.closest('[data-svc]'); if (!c) return; const on = c.getAttribute('aria-pressed') !== 'true'; c.setAttribute('aria-pressed', String(on)); on ? state.services.add(c.dataset.svc) : state.services.delete(c.dataset.svc); run(); });
  $('#lg-clear-sel').addEventListener('click', async () => {
    state.custom = null;
    await run();
    $('button', hist)?.focus();
  });
  hist.addEventListener('keydown', (e) => {
    if (!['ArrowLeft', 'ArrowRight'].includes(e.key)) return;
    e.preventDefault();
    const next = e.key === 'ArrowLeft' ? e.target.previousElementSibling : e.target.nextElementSibling;
    if (!next) return;
    e.target.tabIndex = -1;
    next.tabIndex = 0;
    next.focus();
  });
  hist.addEventListener('click', async (e) => {
    const button = e.target.closest('button');
    if (!button) return;
    const b = hist._buckets[+button.dataset.i];
    state.custom = { from: b.from, to: b.to };
    await run();
    $('#lg-clear-sel').focus({ preventScroll: true });
    Cairn.toast({ title: '已缩小时间范围', message: `${stamp(b.from)} 起的一小段`, duration: 2400 });
  });
  document.addEventListener('click', (e) => {
    if (e.target.closest('[data-reset]')) { state.q = ''; $('#lg-q').value = ''; state.custom = null; state.services.clear(); state.levels = new Set(['ERROR', 'WARN', 'INFO', 'DEBUG']); document.querySelectorAll('#lg-levels .chip').forEach((c) => c.setAttribute('aria-pressed', 'true')); document.querySelectorAll('#lg-services .chip').forEach((c) => c.setAttribute('aria-pressed', 'false')); run(); }
    if (e.target.closest('[data-more]')) { state.limit += PAGE; run(false); }
  });
  document.addEventListener('keydown', (e) => { if (e.key === '/' && !/INPUT|TEXTAREA|SELECT/.test(document.activeElement.tagName) && !drawer.classList.contains('is-open')) { e.preventDefault(); $('#lg-q').focus(); } });

  /* ---------- 详情抽屉 ---------- */
  const jsonHtml = (v, ind = 0) => { const pad = '  '.repeat(ind); if (v && typeof v === 'object') { const ent = Object.entries(v); return '{\n' + ent.map(([k, x], i) => `${pad}  <span class="k">"${esc(k)}"</span>: ${jsonHtml(x, ind + 1)}${i < ent.length - 1 ? ',' : ''}`).join('\n') + `\n${pad}}`; } if (typeof v === 'string') return `<span class="s">"${esc(v)}"</span>`; if (typeof v === 'boolean') return `<span class="b">${v}</span>`; return `<span class="n">${v}</span>`; };
  async function openDrawer(l, trigger) {
    const b = $('#lgd-level'); b.textContent = l.lvl; b.className = 'badge ' + ({ ERROR: 'badge--danger', WARN: 'badge--warning', INFO: 'badge--success', DEBUG: '' }[l.lvl]);
    $('#lgd-msg').textContent = l.msg;
    $('#lgd-kv').innerHTML = `<dt>时间</dt><dd>${stamp(l.ts)}:${String(new Date(l.ts).getSeconds()).padStart(2, '0')}</dd><dt>服务</dt><dd>${esc(l.svc)}</dd><dt>log_id</dt><dd>${esc(l.id)}</dd><dt>trace_id</dt><dd>${esc(l.attrs.trace_id)}</dd>`;
    $('#lgd-json').innerHTML = jsonHtml(l.attrs);
    $('#lgd-sql').textContent = `SELECT *\nFROM logs\nWHERE trace_id = '${l.attrs.trace_id}'\nORDER BY timestamp ASC LIMIT 50`;
    const close = Cairn.openDrawer(drawer, trigger, $('#lg-q'));
    closeDrawer = close;
    const tr = $('#lgd-trace'); tr.innerHTML = '<div class="skeleton" style="height:2rem"></div>';
    const rel = await CairnDemo.traceLogs(l.attrs.trace_id);
    if (closeDrawer !== close || drawer.inert) return;
    tr.innerHTML = rel.length > 1 ? `<div class="panel" style="box-shadow:none">${rel.map((x) => `<div class="log-row" style="cursor:default"><span class="log-row__time">${clock(x.ts)}</span><span class="lvl lvl--${x.lvl}">${x.lvl}</span><span class="log-row__svc">${esc(x.svc)}</span><span class="log-row__msg">${esc(x.msg)}</span></div>`).join('')}</div>` : '<p class="muted" style="font-size:var(--fs-sm)">这个 trace 在示例数据里只有这一条日志。</p>';
  }
  list.addEventListener('click', (e) => { const r = e.target.closest('.log-row[data-i]'); if (r) openDrawer(state.rows[+r.dataset.i], r); });
  drawer.addEventListener('click', (e) => { if (e.target.closest('[data-drawer-close]')) closeDrawer(); });
  document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && drawer.classList.contains('is-open')) closeDrawer(); });

  /* ---------- 保存视图(存在 localStorage,只保存筛选条件,不含日志内容) ---------- */
  const VKEY = 'cairn-demo-views';
  const loadViews = () => { try { return JSON.parse(localStorage.getItem(VKEY)) || []; } catch (_) { return []; } };
  const saveViews = (v) => { try { localStorage.setItem(VKEY, JSON.stringify(v)); } catch (_) {} };
  function renderViews() { const v = loadViews(); $('#lg-views').innerHTML = '<option value="">已保存视图…</option>' + v.map((x, i) => `<option value="${i}">${esc(x.name)}</option>`).join('') + (v.length ? '<option value="__clear">清空所有视图</option>' : ''); }
  function applyState(p) {
    state.q = p.q || ''; $('#lg-q').value = state.q; state.range = p.range || 86400000; state.custom = null; state.anchor = Date.now();
    state.levels = new Set(p.levels && p.levels.length ? p.levels : ['ERROR', 'WARN', 'INFO', 'DEBUG']); state.services = new Set(p.services || []);
    $('#lg-range').querySelectorAll('button').forEach((b) => b.setAttribute('aria-pressed', String(+b.dataset.ms === state.range)));
    $('#lg-levels').querySelectorAll('[data-level]').forEach((c) => c.setAttribute('aria-pressed', String(state.levels.has(c.dataset.level))));
    $('#lg-services').querySelectorAll('[data-svc]').forEach((c) => c.setAttribute('aria-pressed', String(state.services.has(c.dataset.svc)))); run();
  }
  $('#lg-save').addEventListener('click', () => {
    const dlg = CairnApp.makeDialog({ title: '保存当前视图', desc: '只保存搜索词、时间范围和筛选条件,不保存日志内容。', body: '<div class="field"><label for="v-name">视图名称</label><input class="input" id="v-name" maxlength="30" placeholder="例如 payments 错误"><span class="field__error" id="v-err"></span></div>', foot: '<button class="btn btn--ghost" type="button" data-dlg-cancel>取消</button><button class="btn btn--primary" type="button" data-dlg-ok>保存</button>' });
    const close = () => CairnApp.destroyDialog(dlg);
    dlg.addEventListener('click', (e) => { if (e.target.closest('[data-dlg-cancel]') || e.target === dlg) return close(); if (!e.target.closest('[data-dlg-ok]')) return; const name = $('#v-name', dlg).value.trim(); if (!name) { $('#v-err', dlg).textContent = '请填写名称'; return; } const v = loadViews(); v.push({ name, q: state.q, range: state.range, levels: [...state.levels], services: [...state.services] }); saveViews(v.slice(-12)); renderViews(); close(); Cairn.toast({ title: '视图已保存', message: name, type: 'success' }); });
    dlg.addEventListener('dismiss', close); Cairn.modal.open(dlg.id, $('#lg-save'));
  });
  $('#lg-views').addEventListener('change', async (e) => {
    const val = e.target.value; e.target.value = ''; if (!val) return;
    if (val === '__clear') { const ok = await CairnApp.confirmDialog({ title: '清空所有已保存视图?', body: '这只会删除保存的筛选条件,不影响日志。', confirmText: '清空', danger: true }); if (ok) { saveViews([]); renderViews(); Cairn.toast({ title: '已清空', type: 'success' }); } return; }
    const v = loadViews()[+val]; if (v) { applyState(v); Cairn.toast({ title: '已应用视图', message: v.name, duration: 2200 }); }
  });

  /* ---------- 用自然语言提问(演示:规则解析,不是真正的 AI) ---------- */
  const RANGES = [[/(\d+)\s*分钟/, 60e3], [/(\d+)\s*(?:个)?小时/, 3600e3], [/(\d+)\s*天/, 864e5]];
  function interpret(text) {
    const r = { levels: [], services: [], notes: [] }; let ms = 0;
    for (const [re, u] of RANGES) { const m = re.exec(text); if (m) { ms = +m[1] * u; break; } }
    if (/一小时|1小时/.test(text)) ms = 3600e3; if (/半小时/.test(text)) ms = 1800e3; if (/今天|昨天|一天|24/.test(text) && !ms) ms = 864e5;
    if (ms) { const snap = ms <= 9e5 ? 9e5 : ms <= 36e5 ? 36e5 : 864e5; r.range = snap; r.notes.push('时间范围:' + (snap === 9e5 ? '15 分钟' : snap === 36e5 ? '1 小时' : '24 小时') + (ms > 864e5 ? '(演示数据只有 24 小时)' : '')); }
    if (/错误|报错|失败|error|异常/i.test(text)) r.levels.push('ERROR'); if (/警告|warn/i.test(text)) r.levels.push('WARN'); if (/调试|debug/i.test(text)) r.levels.push('DEBUG'); if (/info|信息/i.test(text)) r.levels.push('INFO');
    if (r.levels.length) r.notes.push('级别:' + r.levels.join('、'));
    SERVICES.forEach((s) => { if (text.toLowerCase().includes(s.toLowerCase())) r.services.push(s); }); if (r.services.length) r.notes.push('service:' + r.services.join('、'));
    const kw = /[「"“']([^」"”']+)[」"”']/.exec(text) || /(?:包含|关键词|搜索)\s*([\w.\-]+)/.exec(text); if (kw) { r.q = kw[1]; r.notes.push('关键词:' + kw[1]); }
    return r;
  }
  $('#lg-nl').addEventListener('click', () => {
    const dlg = CairnApp.makeDialog({ title: '用自然语言提问', wide: true, desc: '演示:这里用简单规则识别时间、级别、service 和关键词,不是真正的 AI。结果会先显示,确认后才应用。',
      body: '<div class="field"><label for="nl-text">你想看什么?</label><textarea class="textarea" id="nl-text" placeholder="例如:最近 1 小时 payments 的错误,包含 timeout" style="min-height:5rem"></textarea></div><div class="chips" id="nl-ex"></div><div id="nl-out" aria-live="polite"></div>', foot: '<button class="btn btn--ghost" type="button" data-dlg-cancel>取消</button><button class="btn btn--primary" type="button" data-dlg-ok disabled>应用并搜索</button>' });
    const ex = ['最近 15 分钟 api-gateway 的错误', '最近 1 小时 payments 的错误,包含 timeout', '24 小时内 worker 的警告'], out = $('#nl-out', dlg), ok = $('[data-dlg-ok]', dlg); let parsed = null;
    $('#nl-ex', dlg).innerHTML = ex.map((t) => `<button class="chip" type="button" data-ex="${esc(t)}">${esc(t)}</button>`).join('');
    const upd = () => { const t = $('#nl-text', dlg).value.trim(); parsed = t ? interpret(t) : null; const has = parsed && parsed.notes.length; ok.disabled = !has; out.innerHTML = !t ? '' : has ? `<div class="callout"><svg class="i"><use href="#i-info"/></svg><p><strong>我理解为:</strong>${parsed.notes.map(esc).join(';')}</p></div>` : '<p class="field__hint">没能识别出条件。试试写上时间(如“最近 1 小时”)、级别(“错误”)或 service 名。</p>'; };
    $('#nl-text', dlg).addEventListener('input', upd); const close = () => CairnApp.destroyDialog(dlg);
    dlg.addEventListener('click', (e) => { const x = e.target.closest('[data-ex]'); if (x) { $('#nl-text', dlg).value = x.dataset.ex; upd(); return; } if (e.target.closest('[data-dlg-cancel]') || e.target === dlg) return close(); if (e.target.closest('[data-dlg-ok]') && parsed) { applyState({ q: parsed.q, range: parsed.range, levels: parsed.levels, services: parsed.services }); close(); Cairn.toast({ title: '已应用', message: parsed.notes.join(';'), type: 'success' }); } });
    dlg.addEventListener('dismiss', close); Cairn.modal.open(dlg.id, $('#lg-nl'));
  });
  renderViews(); run();
})();
