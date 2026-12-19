/* 密钥管理:写入 token 与 AI 只读 key */
(() => {
  'use strict';
  const { $, esc, ago, num, stamp, ico, confirmDialog, secretDialog, skeletonRows } = CairnApp;
  const root = $('#keys-root'), modal = $('#key-modal'), form = $('#key-form');
  const SERVICES = CairnDemo.services();
  const ST = { active: ['status--ok', '有效'], grace: ['status--warn', '宽限期'], revoked: ['status--bad', '已吊销'] };
  let type = 'ai_read', services = new Set();

  const scopeText = (k) => {
    const sv = k.scope.services && k.scope.services.length ? k.scope.services.join('、') : '全部 service';
    return k.type === 'ai_read' ? `${sv} · ${k.scope.since_days ? '最近 ' + k.scope.since_days + ' 天' : '时间不限'}` : sv;
  };
  const table = (list, empty) => list.length ? `<div class="panel__body panel__body--flush scroll-x"><table class="data-table"><thead><tr><th scope="col">名称</th><th scope="col">密钥</th><th scope="col">范围</th><th scope="col">最近使用</th><th scope="col" class="num">24h 调用</th><th scope="col">状态</th><th scope="col"><span class="sr-only">操作</span></th></tr></thead><tbody>
    ${list.map((k) => `<tr><td><span class="cell-main">${esc(k.name)}</span><span class="cell-sub">创建于 ${stamp(k.created_at)}${k.expires_at ? ' · 到期 ' + stamp(k.expires_at).slice(0, 10) : ''}</span></td>
      <td class="mono">${esc(k.prefix)}…${esc(k.last4)}</td><td style="max-width:16rem">${esc(scopeText(k))}<span class="cell-sub" style="display:block">限速 ${num(k.rate)}/分钟</span></td>
      <td>${k.last_used_at ? ago(k.last_used_at) : '<span class="muted">从未</span>'}${k.source && k.source !== '-' ? `<span class="cell-sub" style="display:block">来自 ${esc(k.source)}</span>` : ''}</td><td class="num">${num(k.uses24h)}</td>
      <td><span class="status ${ST[k.status][0]}">${ST[k.status][1]}</span>${k.status === 'grace' && k.grace_until ? `<span class="cell-sub" style="display:block">${stamp(k.grace_until)} 失效</span>` : ''}</td>
      <td class="actions">${k.status === 'revoked' ? '' : `<button class="btn btn--link btn--sm" type="button" data-rotate="${k.id}" data-name="${esc(k.name)}">轮换</button><button class="btn btn--link is-danger btn--sm" type="button" data-revoke="${k.id}" data-name="${esc(k.name)}">吊销</button>`}</td></tr>`).join('')}
  </tbody></table></div>` : `<div class="empty"><span class="icon-box">${ico('lock')}</span><h3>${empty[0]}</h3><p>${empty[1]}</p></div>`;

  async function render() {
    root.innerHTML = `<div class="panel">${skeletonRows(3)}</div>`;
    const keys = await CairnDemo.listKeys();
    const ai = keys.filter((k) => k.type === 'ai_read'), wr = keys.filter((k) => k.type === 'write');
    root.innerHTML = `<div class="cols-even" style="grid-template-columns:minmax(0,1fr)">
      <section class="panel" aria-labelledby="k-ai"><div class="panel__head"><div><h2 id="k-ai">AI 只读 key</h2><p>给 AI 助手通过 MCP 查询日志用。只读,可限定 service 和时间范围,有独立限额。</p></div><button class="btn btn--secondary btn--sm" type="button" data-new="ai_read">创建 AI key</button></div>${table(ai, ['还没有 AI 只读 key', '为 Claude Code 或 Cursor 创建一个只读 key,限定它能看的 service 和时间范围。'])}</section>
      <section class="panel" aria-labelledby="k-w"><div class="panel__head"><div><h2 id="k-w">写入 token</h2><p>给采集器和应用写入日志用。只写,不能查询。添加数据源时会自动创建。</p></div><button class="btn btn--secondary btn--sm" type="button" data-new="write">创建写入 token</button></div>${table(wr, ['还没有写入 token', '添加数据源时会自动创建,也可以在这里手动创建。'])}</section></div>`;
  }

  /* ---------- 创建 ---------- */
  function setType(t) {
    type = t; modal.querySelectorAll('#km-type button').forEach((b) => b.setAttribute('aria-pressed', String(b.dataset.type === t)));
    $('#km-type-hint').textContent = t === 'ai_read' ? '给 Claude Code、Cursor 等 AI 助手通过 MCP 查询日志用,只读,有独立限额。' : '给采集器或应用写入日志用,只写,不能查询。';
    $('#km-since-wrap').style.display = t === 'ai_read' ? '' : 'none'; $('#km-rate').value = t === 'ai_read' ? 60 : 1000;
  }
  function openModal(t, trigger) {
    form.reset(); services = new Set(); setType(t || 'ai_read');
    $('#km-services').innerHTML = SERVICES.map((s) => `<button class="chip" type="button" data-svc="${esc(s)}" aria-pressed="false">${esc(s)}</button>`).join('');
    modal.querySelectorAll('[data-err]').forEach((e) => { e.textContent = ''; }); Cairn.modal.open('key-modal', trigger);
  }
  $('#km-type').addEventListener('click', (e) => { const b = e.target.closest('[data-type]'); if (b) setType(b.dataset.type); });
  $('#km-services').addEventListener('click', (e) => { const b = e.target.closest('[data-svc]'); if (!b) return; const on = !services.has(b.dataset.svc); on ? services.add(b.dataset.svc) : services.delete(b.dataset.svc); b.setAttribute('aria-pressed', String(on)); });
  modal.addEventListener('click', (e) => { if (e.target.closest('[data-km-close]')) Cairn.modal.close(modal); });
  $('#btn-new-key').addEventListener('click', (e) => openModal('ai_read', e.currentTarget));
  root.addEventListener('click', (e) => { const n = e.target.closest('[data-new]'); if (n) openModal(n.dataset.new, n); });

  form.addEventListener('submit', async (e) => {
    e.preventDefault(); const name = $('#km-name').value.trim(), rate = +$('#km-rate').value; let bad = false;
    const set = (k, m) => { modal.querySelector(`[data-err=${k}]`).textContent = m; if (m) bad = true; };
    set('name', name ? '' : '请填写名称'); set('rate', rate >= 1 && rate <= 100000 ? '' : '请输入 1 到 100000 之间的数');
    if (bad) { Cairn.toast({ title: '请先修正标出的字段', type: 'error' }); return; }
    const exp = $('#km-exp').value, since = $('#km-since').value;
    const btn = form.querySelector('[type=submit]'); btn.disabled = true;
    const r = await CairnDemo.createKey({ type, name, services: [...services], since_days: type === 'ai_read' && since ? +since : null, rate, expires_at: exp ? Date.now() + exp * 864e5 : null });
    btn.disabled = false; Cairn.modal.close(modal);
    setTimeout(async () => { await secretDialog({ title: '密钥已创建', secret: r.secret }); render(); Cairn.toast({ title: '密钥已创建', message: name, type: 'success' }); }, 280);
  });

  /* ---------- 轮换与吊销 ---------- */
  document.addEventListener('click', async (e) => {
    const rot = e.target.closest('[data-rotate]'), rev = e.target.closest('[data-revoke]');
    if (rot) {
      const ok = await confirmDialog({ title: `轮换「${rot.dataset.name}」?`, body: '会生成一个新密钥,旧密钥进入 <strong>24 小时宽限期</strong>后失效。请在宽限期内把新密钥更新到使用它的地方。', confirmText: '生成新密钥' });
      if (!ok) return; const r = await CairnDemo.rotateKey(rot.dataset.rotate, 24);
      await secretDialog({ title: '新密钥已生成', secret: r.secret, note: '旧密钥将在 24 小时后失效。新密钥只显示这一次。' }); render(); Cairn.toast({ title: '已轮换', message: '旧密钥进入 24 小时宽限期', type: 'success' });
    }
    if (rev) {
      const ok = await confirmDialog({ title: `吊销「${rev.dataset.name}」?`, body: '吊销<strong>立即生效且无法撤销</strong>。使用这个密钥的采集器或 AI 助手会马上失去访问权限。', confirmText: '吊销密钥', danger: true });
      if (!ok) return; await CairnDemo.revokeKey(rev.dataset.revoke); render(); Cairn.toast({ title: '密钥已吊销', type: 'success' });
    }
  });
  render();
})();
