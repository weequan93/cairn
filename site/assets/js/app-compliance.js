/* 合规与审计:按内容删除 + 审计日志 */
(() => {
  'use strict';
  const { $, esc, bytes, num, stamp, ico, confirmDialog, skeletonRows } = CairnApp;
  const AUD = { ai_query: ['AI 查询', 'badge--info'], key_create: ['密钥创建', ''], key_rotate: ['密钥轮换', ''], key_revoke: ['密钥吊销', 'badge--danger'], source_create: ['数据源创建', 'badge--success'], source_delete: ['数据源删除', 'badge--danger'], deletion: ['删除请求', 'badge--warning'], config: ['配置变更', ''] };
  const STAGES = [['registered', '已登记'], ['hidden', '已对查询隐藏'], ['rewriting', '重写中'], ['completed', '已完成']];

  /* ---------- 标签页 ---------- */
  const tabs = { del: [$('#tab-del'), $('#pane-del')], aud: [$('#tab-aud'), $('#pane-aud')] };
  function show(k) { Object.entries(tabs).forEach(([n, [t, p]]) => { t.setAttribute('aria-selected', String(n === k)); p.hidden = n !== k; }); if (k === 'aud') loadAudit(); history.replaceState(null, '', k === 'aud' ? '#audit' : location.pathname); }
  tabs.del[0].addEventListener('click', () => show('del')); tabs.aud[0].addEventListener('click', () => show('aud'));
  $('#cp-tabs').addEventListener('keydown', (e) => { if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') { const k = e.key === 'ArrowRight' ? 'aud' : 'del'; show(k); tabs[k][0].focus(); } });

  /* ---------- 删除请求 ---------- */
  const today = new Date(), iso = (d) => d.toISOString().slice(0, 10);
  $('#del-to').value = iso(today); $('#del-from').value = iso(new Date(today - 30 * 864e5));
  let est = null, pred = null, generation = 0; const form = $('#del-form'), box = $('#del-est');

  form.addEventListener('submit', async (e) => {
    e.preventDefault(); const value = $('#del-value').value.trim(), err = $('#del-value-err');
    err.textContent = value ? '' : '请填写要删除的值'; if (!value) { $('#del-value').focus(); return; }
    if ($('#del-from').value > $('#del-to').value) { Cairn.toast({ title: '开始日期不能晚于结束日期', type: 'error' }); return; }
    const btn = $('#del-estimate'); btn.disabled = true; btn.textContent = '预估中…'; box.innerHTML = '<div class="skeleton" style="height:5rem"></div>';
    const current = ++generation;
    pred = { field: $('#del-field').value, value, from: $('#del-from').value, to: $('#del-to').value };
    const result = await CairnDemo.estimateDeletion(pred);
    btn.disabled = false; btn.textContent = '重新预估';
    if (current !== generation) return;
    est = result;
    box.innerHTML = `<div class="panel" style="box-shadow:none;margin-top:var(--space-4)"><div class="panel__body">
      <strong>预估命中 ${num(est.matched_files)} 个文件,约 ${bytes(est.matched_bytes)}</strong>
      ${est.indexed ? '<p class="muted" style="font-size:var(--fs-sm)">这个字段已建立索引,可以只重写命中的文件,成本较低。</p>' : '<div class="callout callout--warn"><svg class="i"><use href="#i-alert"/></svg><p><strong>这个字段没有索引。</strong>需要扫描范围内的全部文件,耗时和成本都会明显更高。常见的删除维度(如 user_id)建议提前建立索引。</p></div>'}
      <p class="muted" style="font-size:var(--fs-sm)">登记后,命中的日志会<strong>立即</strong>对所有查询(包括 AI)隐藏;物理删除在后台完成。</p>
      <div class="cluster"><button class="btn btn--danger" type="button" id="del-submit">登记删除</button></div></div></div>`;
  });
  form.addEventListener('input', () => {
    generation++;
    if (pred) box.innerHTML = '<p class="field__hint">条件已修改,请重新预估。</p>';
    pred = est = null;
  });
  box.addEventListener('click', async (e) => {
    if (!e.target.closest('#del-submit') || !est) return;
    const ok = await confirmDialog({ title: '登记这条删除请求?', body: `将删除 <span class="mono">${esc(pred.field)} = ${esc(pred.value)}</span> 在 ${esc(pred.from)} 至 ${esc(pred.to)} 的日志,预估 ${num(est.matched_files)} 个文件。<br><strong>登记后立即对查询隐藏,物理删除无法撤销。</strong>`, confirmText: '登记删除', danger: true });
    if (!ok || !est) return;
    const request = { ...pred, matched_files: est.matched_files, matched_bytes: est.matched_bytes };
    pred = est = null; box.innerHTML = ''; $('#del-value').value = '';
    await CairnDemo.createDeletion(request);
    Cairn.toast({ title: '删除请求已登记', message: '命中的日志已对查询隐藏', type: 'success' }); loadDeletions();
  });

  let poll;
  async function loadDeletions() {
    const root = $('#del-list'); if (!root.children.length) root.innerHTML = skeletonRows(2);
    const list = await CairnDemo.listDeletions();
    root.innerHTML = list.length ? `<table class="data-table"><thead><tr><th scope="col">条件</th><th scope="col">登记时间</th><th scope="col" class="num">文件 / 大小</th><th scope="col">进度</th></tr></thead><tbody>${list.map((d) => {
      const idx = STAGES.findIndex((s) => s[0] === d.status);
      return `<tr><td><span class="mono cell-main">${esc(d.predicate.field)} = ${esc(d.predicate.value)}</span><span class="cell-sub">${esc(d.predicate.from)} 至 ${esc(d.predicate.to)} · ${esc(d.created_by)}</span></td><td>${stamp(d.created_at)}</td><td class="num">${num(d.matched_files)} / ${bytes(d.matched_bytes)}</td>
        <td><div class="stage-track" aria-label="进度:${STAGES[idx][1]}">${STAGES.map((s, i) => `<span class="${i < idx || d.status === 'completed' ? 'done' : i === idx ? 'now' : ''}">${i < idx || d.status === 'completed' ? ico('check') : i === idx ? '<span class="spinner" style="width:.75rem;height:.75rem;border-width:2px"></span>' : ''}${s[1]}</span>`).join('')}</div></td></tr>`; }).join('')}</tbody></table>` : `<div class="empty"><span class="icon-box">${ico('shield')}</span><h3>还没有删除请求</h3><p>收到"删除我的数据"这类请求时,在上面登记。登记后命中的日志立即对查询隐藏。</p></div>`;
    clearTimeout(poll); if (list.some((d) => d.status !== 'completed')) poll = setTimeout(loadDeletions, 2000);
  }
  window.addEventListener('pagehide', () => clearTimeout(poll));

  /* ---------- 审计 ---------- */
  let auditRows = [];
  async function loadAudit() {
    const root = $('#aud-list'); root.innerHTML = skeletonRows(5);
    auditRows = await CairnDemo.audit({ type: $('#aud-type').value, q: $('#aud-q').value.trim(), from: Date.now() - $('#aud-range').value * 864e5 });
    root.innerHTML = auditRows.length ? `<table class="data-table"><thead><tr><th scope="col">时间</th><th scope="col">类型</th><th scope="col">内容</th><th scope="col">操作人</th></tr></thead><tbody>${auditRows.map((a) => { const t = AUD[a.type] || [a.type, '']; return `<tr><td class="mono" style="white-space:nowrap">${stamp(a.ts)}</td><td><span class="badge ${t[1]} audit-type">${esc(t[0])}</span></td><td>${esc(a.detail)}</td><td>${esc(a.actor)}</td></tr>`; }).join('')}</tbody></table>` : '<div class="empty"><h3>没有匹配的记录</h3><p>试试放宽时间范围或清除筛选。</p></div>';
  }
  let t; $('#aud-q').addEventListener('input', () => { clearTimeout(t); t = setTimeout(loadAudit, 200); }); $('#aud-type').addEventListener('change', loadAudit); $('#aud-range').addEventListener('change', loadAudit);
  $('#aud-export').addEventListener('click', () => {
    if (!auditRows.length) { Cairn.toast({ title: '没有可导出的记录', type: 'warning' }); return; }
    const q = (v) => '"' + String(v).replace(/"/g, '""') + '"', csv = '﻿时间,类型,内容,操作人\n' + auditRows.map((a) => [stamp(a.ts), (AUD[a.type] || [a.type])[0], a.detail, a.actor].map(q).join(',')).join('\n');
    const url = URL.createObjectURL(new Blob([csv], { type: 'text/csv;charset=utf-8' })), a = document.createElement('a'); a.href = url; a.download = 'cairn-audit-demo.csv'; a.click(); URL.revokeObjectURL(url);
    Cairn.toast({ title: '已导出 CSV', message: `${auditRows.length} 条示例记录`, type: 'success' });
  });

  loadDeletions(); if (location.hash === '#audit') show('aud');
})();
