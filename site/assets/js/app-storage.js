/* 存储与留存 */
(() => {
  'use strict';
  const { $, esc, bytes, num, ago, ico, confirmDialog, makeDialog, destroyDialog, areaChart } = CairnApp;
  const root = $('#st-root'), SERVICES = CairnDemo.services();

  async function render() {
    const [st, usage, ret] = await Promise.all([CairnDemo.storage(), CairnDemo.usage(), CairnDemo.retention()]);
    const pct = Math.round(st.disk_used_gb / st.disk_total_gb * 100);
    root.innerHTML = `
      <div class="metrics">
        <div class="panel metric"><div class="metric__label">${ico('database')}原始大小</div><div class="metric__value">${bytes(usage.raw_bytes).split(' ')[0]}<small>${bytes(usage.raw_bytes).split(' ')[1]}</small></div><div class="metric__note">未压缩的日志总量</div></div>
        <div class="panel metric"><div class="metric__label">${ico('box')}压缩后</div><div class="metric__value">${bytes(usage.compressed_bytes).split(' ')[0]}<small>${bytes(usage.compressed_bytes).split(' ')[1]}</small></div><div class="metric__note">${num(usage.files)} 个文件</div></div>
        <div class="panel metric"><div class="metric__label">${ico('bolt')}压缩比</div><div class="metric__value">${usage.ratio.toFixed(1)}<small>×</small></div><div class="metric__note">示例数据,真实比例待实测</div></div>
        <div class="panel metric"><div class="metric__label">${ico('cloud')}本月估算成本</div><div class="metric__value">$${usage.est_cost.toFixed(2)}</div><div class="metric__note">按 $${st.price_per_gb}/GB·月,不含请求与流量费</div></div>
      </div>
      <div class="cols-2">
        <section class="panel" aria-labelledby="st-trend-t"><div class="panel__head"><div><h2 id="st-trend-t">压缩后用量(近 30 天)</h2><p>单位 GB</p></div></div><div class="panel__body" id="st-trend"></div></section>
        <section class="panel" aria-labelledby="st-wal-t"><div class="panel__head"><h2 id="st-wal-t">本地热存储</h2><span class="status ${st.wal_ok ? 'status--ok' : 'status--warn'}">${st.wal_ok ? '正常' : '积压偏高'}</span></div>
          <div class="panel__body"><dl class="kv"><dt>WAL 积压</dt><dd>${st.wal_backlog_mb} MB</dd><dt>最近上传</dt><dd>${ago(st.last_upload_at)}</dd></dl>
            <div><div style="display:flex;justify-content:space-between;font-size:var(--fs-xs);color:var(--text-muted);margin-bottom:6px"><span>本地磁盘</span><span>${st.disk_used_gb} / ${st.disk_total_gb} GB</span></div><div class="meter ${pct > 80 ? 'meter--bad' : 'meter--ok'}"><i style="width:${pct}%"></i></div></div>
            <p class="field__hint">WAL 在对象存储确认写入后才会删除。积压持续升高说明上传出了问题。</p></div></section>
      </div>
      <section class="panel" aria-labelledby="st-conn-t"><div class="panel__head"><div><h2 id="st-conn-t">对象存储连接</h2><p>凭证通过环境变量或文件注入,这个页面不保存任何存储凭证。</p></div>
        <div class="cluster"><label class="sr-only" for="st-mode">演示结果</label><select class="select input" id="st-mode" style="width:auto;height:2.25rem;padding-block:0" aria-label="演示:选择测试结果"><option value="ok">演示:连接成功</option><option value="denied">演示:无权限</option><option value="nobucket">演示:桶不存在</option><option value="network">演示:网络不通</option></select><button class="btn btn--secondary btn--sm" type="button" id="st-test">测试连接</button></div></div>
        <div class="panel__body"><dl class="kv"><dt>类型</dt><dd>${esc(st.type)}</dd><dt>桶</dt><dd>${esc(st.bucket)}</dd><dt>前缀</dt><dd>${esc(st.prefix)}</dd><dt>区域</dt><dd>${esc(st.region)}</dd><dt>凭证</dt><dd>环境变量 CAIRN_S3_ACCESS_KEY / CAIRN_S3_SECRET_KEY</dd></dl><div id="st-test-result" aria-live="polite"></div></div></section>
      <section class="panel" aria-labelledby="st-ret-t"><div class="panel__head"><div><h2 id="st-ret-t">保留期</h2><p>到期的分区整个删除,成本很低。缩短保留期会先显示影响。</p></div><button class="btn btn--secondary btn--sm" type="button" data-edit="__new">为 service 单独设置</button></div>
        <div class="panel__body panel__body--flush scroll-x"><table class="data-table"><thead><tr><th scope="col">范围</th><th scope="col" class="num">保留天数</th><th scope="col"><span class="sr-only">操作</span></th></tr></thead><tbody>
          <tr><td><span class="cell-main">默认</span><span class="cell-sub">未单独设置的 service</span></td><td class="num">${ret.default_days} 天</td><td class="actions"><button class="btn btn--link btn--sm" type="button" data-edit="default">修改</button></td></tr>
          ${Object.entries(ret.overrides).map(([s, d]) => `<tr><td><span class="cell-main mono">${esc(s)}</span></td><td class="num">${d} 天</td><td class="actions"><button class="btn btn--link btn--sm" type="button" data-edit="${esc(s)}">修改</button><button class="btn btn--link is-danger btn--sm" type="button" data-unset="${esc(s)}">恢复默认</button></td></tr>`).join('')}
        </tbody></table></div></section>`;
    areaChart($('#st-trend'), usage.trend.map((p) => ({ v: p.gb, tick: `${new Date(p.t).getMonth() + 1}/${new Date(p.t).getDate()}`, label: `${new Date(p.t).getMonth() + 1}/${new Date(p.t).getDate()}` })), { fmt: (v) => v + ' GB' });
  }

  root.addEventListener('click', async (e) => {
    if (e.target.closest('#st-test')) {
      const btn = $('#st-test'), out = $('#st-test-result'); btn.disabled = true; btn.textContent = '测试中…'; out.innerHTML = '';
      const r = await CairnDemo.testStorage($('#st-mode').value); btn.disabled = false; btn.textContent = '测试连接';
      out.innerHTML = r.ok ? `<div class="callout" style="background:var(--success-soft)"><svg class="i" style="color:var(--success)"><use href="#i-check"/></svg><p><strong>连接正常</strong>,往返延迟 ${r.latency_ms} ms。</p></div>` : `<div class="callout callout--warn"><svg class="i"><use href="#i-alert"/></svg><p><strong>${esc(r.message)}</strong>(${esc(r.code)})<br>${esc(r.hint)}</p></div>`;
      Cairn.toast({ title: r.ok ? '连接成功' : '连接失败', message: r.ok ? '' : r.message, type: r.ok ? 'success' : 'error' }); return;
    }
    const ed = e.target.closest('[data-edit]'); if (ed) return editRetention(ed.dataset.edit);
    const un = e.target.closest('[data-unset]');
    if (un) { const ok = await confirmDialog({ title: `让 ${un.dataset.unset} 恢复默认保留期?`, body: '它会改用默认保留期。如果默认值更短,超出的分区会在下一次清理时删除。', confirmText: '恢复默认' }); if (ok) { await CairnDemo.removeOverride(un.dataset.unset); Cairn.toast({ title: '已恢复默认', type: 'success' }); render(); } }
  });

  /* ---------- 修改保留期:先预估影响,再确认 ---------- */
  async function editRetention(scope) {
    const ret = await CairnDemo.retention(), isNew = scope === '__new';
    const free = SERVICES.filter((s) => !(s in ret.overrides));
    if (isNew && !free.length) { Cairn.toast({ title: '所有 service 都已单独设置', type: 'info' }); return; }
    const cur = isNew ? ret.default_days : scope === 'default' ? ret.default_days : ret.overrides[scope];
    const dlg = makeDialog({ title: isNew ? '为 service 单独设置保留期' : `修改保留期:${scope === 'default' ? '默认' : scope}`, desc: '改小保留期会删除超出的分区,请先看下面的影响。',
      body: `<form id="ret-form" novalidate style="display:grid;gap:var(--space-4)">${isNew ? `<div class="field"><label for="ret-scope">service</label><select class="select input" id="ret-scope">${free.map((s) => `<option>${esc(s)}</option>`).join('')}</select></div>` : ''}
        <div class="field"><label for="ret-days">保留天数</label><input class="input" id="ret-days" type="number" min="1" max="3650" value="${cur}"><span class="field__error" id="ret-err"></span></div><div id="ret-impact" aria-live="polite"></div></form>`,
      foot: `<button class="btn btn--ghost" type="button" data-dlg-cancel>取消</button><button class="btn btn--primary" type="button" data-dlg-ok id="ret-save">保存</button>` });
    const impact = $('#ret-impact', dlg), days = $('#ret-days', dlg), sc = () => (isNew ? $('#ret-scope', dlg).value : scope);
    const save = $('#ret-save', dlg), form = $('#ret-form', dlg);
    let revision = 0, timeout, preview;
    const calc = () => {
      const current = ++revision, d = Number(days.value), scope = sc();
      clearTimeout(timeout);
      save.disabled = true;
      preview = null;
      impact.replaceChildren();
      const valid = Number.isInteger(d) && d >= 1 && d <= 3650;
      $('#ret-err', dlg).textContent = valid ? '' : '请输入 1 到 3650 之间的整数';
      if (!valid) return;
      timeout = setTimeout(async () => {
        const result = await CairnDemo.retentionDryRun({ scope, days: d });
        if (current !== revision || !dlg.open) return;
        preview = { scope, days: d, ...result };
        save.disabled = false;
        impact.innerHTML = result.partitions > 0 ? `<div class="callout callout--warn"><svg class="i"><use href="#i-alert"/></svg><p><strong>将删除 ${num(result.partitions)} 个分区,约 ${bytes(result.bytes)}。</strong>删除后无法恢复。</p></div>` : '<p class="field__hint">不会删除任何已有数据。</p>';
      }, 160);
    };
    form.addEventListener('input', calc);
    form.addEventListener('submit', (e) => { e.preventDefault(); save.click(); });
    calc();
    dlg.addEventListener('click', async (e) => {
      if (e.target.closest('[data-dlg-cancel]') || e.target === dlg) return destroyDialog(dlg);
      if (!e.target.closest('[data-dlg-ok]') || !preview || save.disabled) return;
      const plan = preview;
      save.disabled = true;
      if (plan.partitions > 0) {
        const ok = await confirmDialog({ title: '确认缩短保留期?', body: `超出 ${plan.days} 天的 ${num(plan.partitions)} 个分区会被删除,<strong>无法恢复</strong>。`, confirmText: '确认并删除', danger: true });
        if (plan !== preview) return;
        if (!ok) { save.disabled = false; return; }
      }
      await CairnDemo.setRetention({ scope: plan.scope, days: plan.days });
      destroyDialog(dlg);
      Cairn.toast({ title: '保留期已更新', message: `${plan.scope === 'default' ? '默认' : plan.scope}:${plan.days} 天`, type: 'success' });
      render();
    });
    dlg.addEventListener('dismiss', () => destroyDialog(dlg)); Cairn.modal.open(dlg.id);
  }
  render();
})();
