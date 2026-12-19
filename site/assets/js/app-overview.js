/* 概览页 */
(() => {
  'use strict';
  const { $, esc, num, bytes, ago, stamp, SCENARIOS, ico, areaChart } = CairnApp;
  const root = $('#ov-root');
  const AUD = { ai_query: ['AI 查询', 'badge--info'], key_create: ['密钥', ''], key_rotate: ['密钥', ''], key_revoke: ['密钥', 'badge--danger'], source_create: ['数据源', 'badge--success'], source_delete: ['数据源', 'badge--danger'], deletion: ['删除', 'badge--warning'], config: ['配置', ''] };
  const STATUS = { ok: ['status--ok', '正常'], idle: ['status--warn', '静默'], bad: ['status--bad', '异常'] };

  CairnDemo.overview().then((d) => {
    if (!d.sources.length) {
      root.innerHTML = `<div class="panel"><div class="empty"><span class="icon-box">${ico('database')}</span><h3>还没有数据源</h3><p>添加第一个数据源,按向导 5 分钟内就能看到第一条日志。</p><a class="btn btn--primary" href="sources.html?new=1">添加第一个数据源</a></div></div>`;
      return;
    }
    const online = d.sources.filter((s) => s.status === 'ok').length;
    root.innerHTML = `
      <div class="metrics">
        <div class="panel metric"><div class="metric__label">${ico('bolt')}过去 24 小时写入</div><div class="metric__value">${num(d.total24)}<small>条</small></div><div class="metric__note">${num(Math.round(d.total24 / 86400))} 条/秒(平均)</div></div>
        <div class="panel metric"><div class="metric__label">${ico('database')}数据源在线</div><div class="metric__value">${online}<small>/ ${d.sources.length}</small></div><div class="metric__note">${d.sources.length - online ? `${d.sources.length - online} 个静默或异常` : '全部正常'}</div></div>
        <div class="panel metric"><div class="metric__label">${ico('alert')}ERROR(24 小时)</div><div class="metric__value" style="color:var(--danger)">${num(d.errors24)}</div><div class="metric__note"><a href="logs.html?level=ERROR">查看错误日志 →</a></div></div>
        <div class="panel metric"><div class="metric__label">${ico('box')}存储用量(压缩后)</div><div class="metric__value">${bytes(d.usage.compressed_bytes).split(' ')[0]}<small>${bytes(d.usage.compressed_bytes).split(' ')[1]}</small></div><div class="metric__note">压缩比 ${d.usage.ratio.toFixed(1)}×,本月估算 $${d.usage.est_cost.toFixed(2)}</div></div>
      </div>
      <div class="cols-2">
        <section class="panel" aria-labelledby="ov-chart-t"><div class="panel__head"><div><h2 id="ov-chart-t">写入量(每小时)</h2><p>示例数据,将鼠标移到曲线上查看具体数值</p></div></div><div class="panel__body" id="ov-chart"></div></section>
        <section class="panel" aria-labelledby="ov-src-t"><div class="panel__head"><h2 id="ov-src-t">数据源状态</h2><a class="btn btn--link btn--sm" href="sources.html">全部</a></div>
          <div class="panel__body panel__body--flush">${d.sources.slice(0, 5).map((s) => `<div style="display:flex;justify-content:space-between;gap:var(--space-3);padding:var(--space-4) var(--space-5);border-bottom:1px solid var(--border)"><div><strong style="font-size:var(--fs-sm)">${esc(s.name)}</strong><div class="cell-sub" style="color:var(--text-faint);font-size:var(--fs-xs)">${esc(SCENARIOS[s.scenario] || s.scenario)} · ${s.last_seen_at ? ago(s.last_seen_at) + '收到' : '尚未收到'}</div></div><span class="status ${STATUS[s.status][0]}">${STATUS[s.status][1]}</span></div>`).join('')}</div></section>
      </div>
      <section class="panel" aria-labelledby="ov-aud-t"><div class="panel__head"><h2 id="ov-aud-t">最近审计</h2><a class="btn btn--link btn--sm" href="compliance.html#audit">查看全部</a></div>
        <div class="panel__body panel__body--flush scroll-x"><table class="data-table"><thead><tr><th scope="col">时间</th><th scope="col">类型</th><th scope="col">内容</th><th scope="col">操作人</th></tr></thead><tbody>
          ${d.audit.map((a) => { const t = AUD[a.type] || [a.type, '']; return `<tr><td class="mono" style="white-space:nowrap">${stamp(a.ts)}</td><td><span class="badge ${t[1]} audit-type">${esc(t[0])}</span></td><td>${esc(a.detail)}</td><td>${esc(a.actor)}</td></tr>`; }).join('')}
        </tbody></table></div></section>`;
    const pts = d.series.map((p) => ({ v: p.n, tick: `${String(new Date(p.t).getHours()).padStart(2, '0')}:00`, label: `${String(new Date(p.t).getHours()).padStart(2, '0')}:00` }));
    areaChart($('#ov-chart'), pts, { fmt: (v) => num(v) + ' 条' });
  });
})();
