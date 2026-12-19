/* 解析规则:样本 → 识别 → 预览 → 回测 → 启用 */
(() => {
  'use strict';
  const { $, esc, ico, skeletonRows } = CairnApp;
  const SERVICES = CairnDemo.services();
  const SAMPLES = {
    nginx: '10.0.0.1 - - [14/Dec/2026:10:00:01 +0800] "GET /v1/cart HTTP/1.1" 200 512\n10.0.0.2 - - [14/Dec/2026:10:00:02 +0800] "POST /v1/checkout HTTP/1.1" 500 12\nthis line is not an access log\n10.0.0.4 - - [14/Dec/2026:10:00:04 +0800] "GET /v1/items HTTP/1.1" 304 0',
    json: '{"level":"info","msg":"user login","user":{"id":"u_1"}}\n{"level":"error","msg":"db timeout","ms":5000}\nnot json at all',
    logfmt: 'level=info msg="user login" user=u_1\nlevel=warn msg="slow query" ms=900\nplain text without pairs',
    regex: Array.from({ length: 20 }, (_, i) => `2026-12-14 10:00:${String(i).padStart(2, '0')} [${i % 4 === 0 ? 'ERROR' : 'INFO'}] payments: event ${i}`).concat('garbage line').join('\n')
  };
  const REGEX_DEFAULT = '^(?<date>\\S+ \\S+) \\[(?<level>\\w+)\\] (?<service>\\w+): (?<msg>.*)$';
  const KINDNAME = { json: 'JSON', logfmt: 'logfmt', nginx: 'nginx', regex: '正则' };
  const st = { kind: 'nginx', passed: false, success: 0 };
  const sample = $('#pr-sample'), preview = $('#pr-preview'), summary = $('#pr-summary');

  /* ---------- 已有规则 ---------- */
  async function renderList() {
    const root = $('#pr-list'); root.innerHTML = skeletonRows(2);
    const list = await CairnDemo.listParsers();
    root.innerHTML = list.length ? `<table class="data-table"><thead><tr><th scope="col">名称</th><th scope="col">格式</th><th scope="col">绑定</th><th scope="col" class="num">回测成功率</th><th scope="col">版本</th><th scope="col">启用</th></tr></thead><tbody>${list.map((p) => `<tr><td class="cell-main">${esc(p.name)}</td><td>${esc(KINDNAME[p.kind] || p.kind)}</td><td class="mono">${esc(p.bound)}</td><td class="num">${(p.success * 100).toFixed(1)}%${p.success < 0.97 ? ' <span class="badge badge--warning">偏低</span>' : ''}</td><td>v${p.version}</td><td><label class="switch"><input type="checkbox" data-toggle="${p.id}" ${p.status === 'active' ? 'checked' : ''} aria-label="启用 ${esc(p.name)}"><i></i></label></td></tr>`).join('')}</tbody></table>` : `<div class="empty"><span class="icon-box">${ico('filter')}</span><h3>还没有解析规则</h3><p>没有规则时,日志会按原文保存。在下面粘贴几行样本来创建第一条。</p></div>`;
  }
  $('#pr-list').addEventListener('change', async (e) => { const t = e.target.closest('[data-toggle]'); if (!t) return; await CairnDemo.toggleParser(t.dataset.toggle); Cairn.toast({ title: t.checked ? '规则已启用' : '规则已停用', type: 'success', duration: 2200 }); });

  /* ---------- 编辑器 ---------- */
  let revision = 0, previewRequest = 0, t1;
  function invalidateTest() {
    revision++;
    previewRequest++;
    st.passed = false;
    $('#pr-enable').disabled = true;
    $('#pr-meter').style.width = '0';
    $('#pr-meter').parentElement.className = 'meter';
    $('#pr-bt-text').textContent = '启用前需要回测,成功率不低于 95%';
  }
  function setKind(k, loadSample) {
    st.kind = k;
    clearTimeout(t1);
    invalidateTest();
    $('#pr-detect').textContent = '';
    $('#pr-kind').querySelectorAll('button').forEach((b) => b.setAttribute('aria-pressed', String(b.dataset.kind === k)));
    $('#pr-regex-wrap').hidden = k !== 'regex'; if (k === 'regex' && !$('#pr-regex').value) $('#pr-regex').value = REGEX_DEFAULT;
    if (loadSample) sample.value = SAMPLES[k]; $('#pr-name').value = KINDNAME[k] + ' 日志(新)'; refresh();
  }
  const lines = () => sample.value.split('\n').filter((l) => l.trim()).slice(0, 20);
  async function refresh() {
    const ls = lines(), request = ++previewRequest; $('#pr-regex-err').textContent = '';
    if (!ls.length) { preview.innerHTML = '<div class="empty" style="padding:var(--space-8)"><p>在左侧粘贴样本日志,这里会显示解析结果。</p></div>'; summary.textContent = ''; return; }
    const res = await CairnDemo.preview({ kind: st.kind, spec: $('#pr-regex').value, lines: ls });
    if (request !== previewRequest) return;
    const ok = res.filter((r) => r.ok).length, cols = [...new Set(res.flatMap((r) => r.ok ? Object.keys(r.fields) : []))].slice(0, 6);
    summary.innerHTML = `<strong style="color:${ok === res.length ? 'var(--success)' : 'var(--warning)'}">${ok} / ${res.length} 行解析成功</strong>${ok < res.length ? ',失败的行会按原文保存并标记 parse_error' : ''}`;
    const bad = res.find((r) => !r.ok && st.kind === 'regex' && /无效/.test(r.error || '')); if (bad) $('#pr-regex-err').textContent = bad.error;
    preview.innerHTML = `<table class="data-table preview-table"><thead><tr><th scope="col">原文</th>${cols.map((c) => `<th scope="col">${esc(c)}</th>`).join('')}</tr></thead><tbody>${res.map((r) => `<tr class="${r.ok ? '' : 'is-fail'}"><td><span class="raw" title="${esc(r.raw)}">${esc(r.raw)}</span></td>${r.ok ? cols.map((c) => `<td>${esc(r.fields[c] ?? '')}</td>`).join('') : `<td colspan="${Math.max(1, cols.length)}" style="color:var(--danger)">${esc(r.error)}</td>`}</tr>`).join('')}</tbody></table>`;
  }
  sample.addEventListener('input', () => {
    invalidateTest();
    const current = revision;
    clearTimeout(t1); t1 = setTimeout(async () => {
      const d = await CairnDemo.detect(lines()); const hint = $('#pr-detect');
      if (current !== revision) return;
      if (d.kind !== 'unknown' && d.kind !== st.kind) { hint.innerHTML = `看起来像 <strong>${KINDNAME[d.kind]}</strong> 格式(${Math.round(d.confidence * 100)}%)。<button class="btn btn--link btn--sm" type="button" id="pr-apply-detect" data-k="${d.kind}">切换过去</button>`; }
      else hint.textContent = d.kind === st.kind ? `已识别为 ${KINDNAME[d.kind]} 格式` : '无法自动识别,可以选择「正则」自己写';
      refresh();
    }, 200);
  });
  $('#pr-detect').addEventListener('click', (e) => { const b = e.target.closest('#pr-apply-detect'); if (b) { setKind(b.dataset.k, false); $('#pr-detect').textContent = `已切换为 ${KINDNAME[b.dataset.k]}`; } });
  $('#pr-kind').addEventListener('click', (e) => { const b = e.target.closest('[data-kind]'); if (b) setKind(b.dataset.kind, true); });
  $('#pr-regex').addEventListener('input', () => { invalidateTest(); refresh(); });
  $('#pr-bound').addEventListener('change', () => { invalidateTest(); refresh(); });
  $('#pr-bound').innerHTML = SERVICES.map((s) => `<option>${esc(s)}</option>`).join('');

  /* ---------- 回测与启用 ---------- */
  $('#pr-backtest').addEventListener('click', async () => {
    const current = revision;
    $('#pr-enable').disabled = true;
    st.passed = false;
    const btn = $('#pr-backtest'), m = $('#pr-meter'); btn.disabled = true; btn.textContent = '回测中…'; m.style.width = '15%'; m.parentElement.className = 'meter';
    const r = await CairnDemo.backtest({ kind: st.kind, spec: $('#pr-regex').value, lines: lines() });
    btn.disabled = false; btn.textContent = '重新回测';
    if (current !== revision) return;
    m.style.width = (r.success * 100) + '%'; st.success = r.success; st.passed = r.success >= 0.95;
    m.parentElement.className = 'meter ' + (st.passed ? 'meter--ok' : 'meter--bad');
    $('#pr-bt-text').textContent = `回测 ${r.total} 行,成功 ${r.ok} 行(${(r.success * 100).toFixed(0)}%)${st.passed ? ',可以启用' : ',低于 95%,请先修正规则'}`;
    $('#pr-enable').disabled = !st.passed; Cairn.toast({ title: st.passed ? '回测通过' : '回测未通过', message: `成功率 ${(r.success * 100).toFixed(0)}%`, type: st.passed ? 'success' : 'warning' });
  });
  $('#pr-enable').addEventListener('click', async () => {
    const name = $('#pr-name').value.trim() || KINDNAME[st.kind] + ' 日志'; if (!st.passed) return;
    const bound = $('#pr-bound').value;
    st.passed = false;
    $('#pr-enable').disabled = true;
    await CairnDemo.saveParser({ name, kind: st.kind, spec: $('#pr-regex').value, bound, success: st.success });
    renderList(); Cairn.toast({ title: '规则已启用', message: `${name} → ${bound}`, type: 'success' });
  });

  /* ---------- 根据样本生成正则(演示:按第一行的 token 结构推断) ---------- */
  function generate(line) {
    const TOK = /(\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d(?:[.,]\d+)?)|(\b\d{1,3}(?:\.\d{1,3}){3}\b)|\[(ERROR|WARN|WARNING|INFO|DEBUG)\]|\b(ERROR|WARN|WARNING|INFO|DEBUG)\b|(\[[^\]]*\])|("[^"]*")|(\b\d+\b)|(\S+)/g;
    const used = {}, name = (b) => { used[b] = (used[b] || 0) + 1; return used[b] > 1 ? b + used[b] : b; };
    let out = '', last = 0, m;
    while ((m = TOK.exec(line))) {
      const gap = line.slice(last, m.index); out += gap ? gap.replace(/[.*+?^${}()|[\]]/g, '\\$&').replace(/\s+/g, '\\s+') : '';
      if (m[1]) out += `(?<${name('ts')}>\\S+[ T]\\S+)`; else if (m[2]) out += `(?<${name('ip')}>\\d{1,3}(?:\\.\\d{1,3}){3})`;
      else if (m[3]) out += `\\[(?<${name('level')}>\\w+)\\]`; else if (m[4]) out += `(?<${name('level')}>[A-Z]+)`;
      else if (m[5]) out += `\\[(?<${name('bracket')}>[^\\]]*)\\]`; else if (m[6]) out += `"(?<${name('quoted')}>[^"]*)"`;
      else if (m[7]) out += `(?<${name('num')}>\\d+)`; else out += `(?<${name('word')}>\\S+)`;
      last = TOK.lastIndex;
    }
    out = out.replace(/(?:\\s\+\(\?<word\d*>\\S\+\))+$/, '\\s+(?<message>.*)'); // 末尾连续的普通词合并成 message,避免行长度不同就匹配失败
    return '^' + out + '$';
  }
  $('#pr-gen').addEventListener('click', () => {
    const first = lines()[0]; if (!first) { Cairn.toast({ title: '请先粘贴样本', type: 'warning' }); return; }
    setKind('regex', false); $('#pr-regex').value = generate(first); refresh(); Cairn.toast({ title: '已生成正则', message: '请检查右侧预览,再点回测', type: 'success' });
  });

  renderList(); setKind('nginx', true);
})();
