/* 数据源列表与接入向导 */
(() => {
  'use strict';
  const { $, esc, ago, num, ico, SCENARIOS, confirmDialog, skeletonRows } = CairnApp;
  const root = $('#src-root'), modal = $('#wizard-modal');
  const STATUS = { ok: ['status--ok', '正常'], idle: ['status--warn', '静默'], bad: ['status--bad', '异常'] };

  /* ---------- 列表 ---------- */
  async function render() {
    root.innerHTML = skeletonRows(4);
    const list = await CairnDemo.listSources();
    if (!list.length) {
      root.innerHTML = `<div class="empty"><span class="icon-box">${ico('database')}</span><h3>还没有数据源</h3><p>数据源告诉 Cairn 日志从哪里来。按向导添加后,页面会实时确认是否收到数据。</p><button class="btn btn--primary" type="button" data-add>添加第一个数据源</button></div>`;
      return;
    }
    root.innerHTML = `<table class="data-table"><thead><tr><th scope="col">名称</th><th scope="col">场景</th><th scope="col">service</th><th scope="col">最近收到</th><th scope="col" class="num">24h 写入</th><th scope="col" class="num">解析失败</th><th scope="col">状态</th><th scope="col"><span class="sr-only">操作</span></th></tr></thead><tbody>
      ${list.map((s) => `<tr><td><span class="cell-main">${esc(s.name)}</span><span class="cell-sub">${esc(s.env)}</span></td><td>${esc(SCENARIOS[s.scenario] || s.scenario)}</td><td class="mono">${esc(s.service)}</td>
        <td>${s.last_seen_at ? ago(s.last_seen_at) : '<span class="muted">尚未收到</span>'}</td><td class="num">${num(s.per24h)}</td>
        <td class="num">${(s.parse_fail * 100).toFixed(1)}%${s.parse_fail > 0.03 ? ' <span class="badge badge--warning">偏高</span>' : ''}</td>
        <td><span class="status ${STATUS[s.status][0]}">${STATUS[s.status][1]}</span></td>
        <td class="actions"><a class="btn btn--link btn--sm" href="logs.html?service=${encodeURIComponent(s.service)}">看日志</a><button class="btn btn--link is-danger btn--sm" type="button" data-del="${s.id}" data-name="${esc(s.name)}">删除</button></td></tr>`).join('')}
    </tbody></table>`;
  }
  root.addEventListener('click', async (e) => {
    if (e.target.closest('[data-add]')) return openWizard();
    const b = e.target.closest('[data-del]'); if (!b) return;
    const ok = await confirmDialog({ title: `删除数据源「${b.dataset.name}」?`, body: '它绑定的写入 token 会一并吊销,使用它的采集器将无法继续写入。<strong>已经写入的日志不会被删除。</strong>', confirmText: '删除数据源', danger: true });
    if (!ok) return; await CairnDemo.deleteSource(b.dataset.del); Cairn.toast({ title: '数据源已删除', type: 'success' }); render();
  });

  /* ---------- 向导 ---------- */
  const SC = [
    ['server', '服务器', '在 Linux 服务器上采集日志文件', 'terminal'],
    ['docker', 'Docker', '采集容器标准输出', 'box'],
    ['k8s', 'Kubernetes', '以 DaemonSet 采集 Pod 日志', 'layers'],
    ['otel', 'OpenTelemetry SDK', '应用内直接导出 OTLP', 'bolt'],
    ['http', 'HTTP / curl', '先发一条测试日志验证', 'arrow'],
    ['loki', '已有 Loki / Fluent Bit', '只需改输出地址', 'cloud']
  ];
  const ADDR = 'https://logs.example.invalid';
  const env = c => `export CAIRN_URL='${ADDR}'\nexport CAIRN_SERVICE='${c.service}'\nexport CAIRN_WRITE_TOKEN='${c.secret}'`;
  const COMMANDS = {
    server: c => ['Vector · 预览', `${env(c)}\nexport CAIRN_LOG_PATH='/var/log/myapp/*.log'\nbash deploy/vector/install.sh --render "$PWD/collector-preview"`],
    docker: c => ['Docker Compose · 验证配置', `${env(c)}\n# 只采集已设置 cairn.collect=true 的容器\ndocker compose -f deploy/vector/compose.yaml config --quiet`],
    k8s: c => ['Helm · 配置预览', `${env(c)}\n# 使用已有的 Secret，不将令牌写入 chart 配置\nhelm template cairn-agent deploy/cairn-agent -n observability \\\n  --set-string endpoint="$CAIRN_URL" --set-string service="$CAIRN_SERVICE" \\\n  --set-string existingSecret=cairn-write`],
    otel: c => ['OpenTelemetry · 环境变量', `${env(c)}\nexport OTEL_SERVICE_NAME="$CAIRN_SERVICE"\nexport OTEL_LOGS_EXPORTER=otlp\nexport OTEL_EXPORTER_OTLP_LOGS_ENDPOINT="$CAIRN_URL/v1/logs"\nexport OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=http/protobuf\nexport OTEL_EXPORTER_OTLP_LOGS_HEADERS="Authorization=Bearer%20$CAIRN_WRITE_TOKEN"`],
    http: c => ['发送一条测试日志', `curl -X POST "${ADDR}/ingest/ndjson" \\\n  -H "Authorization: Bearer ${c.secret}" \\\n  -H "Content-Type: application/x-ndjson" \\\n  --data-binary '{"level":"info","service":"${c.service}","message":"hello cairn"}'`],
    loki: c => ['Loki push · 客户端配置', `clients:\n  - url: ${ADDR}/loki/api/v1/push\n    bearer_token: ${c.secret}\n    external_labels:\n      service: "${c.service}"\n      env: "${c.env}"`]
  };
  const DESC = ['选一个最接近你环境的场景。', '给这个数据源起个名字,并告诉我们日志里的 service 名。', '预览接入配置，演示模式无需运行。', '正在确认是否收到第一条日志。'];
  let step = 1, ctx = {}, poll = null;

  function go(n) {
    step = n;
    modal.querySelectorAll('.wizard-pane').forEach((p) => p.classList.toggle('is-active', +p.dataset.pane === n));
    modal.querySelectorAll('#wz-steps li').forEach((li, i) => { li.classList.toggle('is-active', i + 1 === n); li.classList.toggle('is-done', i + 1 < n); li.querySelector('.n').innerHTML = i + 1 < n ? ico('check') : String(i + 1); });
    $('#wz-desc').textContent = DESC[n - 1];
    // The source and its write token already exist once the command is shown.
    $('#wz-back').style.visibility = n === 2 ? 'visible' : 'hidden';
    $('#wz-back').disabled = false;
    const next = $('#wz-next'); next.disabled = false;
    next.textContent = ['下一步', '生成命令', '模拟接收日志', '完成'][n - 1];
    if (n === 1) next.disabled = !ctx.scenario;
  }
  function openWizard() {
    ctx = {}; stopPoll();
    $('#wz-scenarios').innerHTML = SC.map(([id, name, desc, ic]) => `<button class="scenario" type="button" data-sc="${id}" aria-pressed="false"><strong>${ico(ic)}${name}</strong><span>${desc}</span></button>`).join('');
    $('#wz-name').value = ''; $('#wz-service').value = ''; $('#wz-sim-timeout').checked = false;
    modal.querySelectorAll('[data-err]').forEach((e) => { e.textContent = ''; });
    resetWait(); go(1); Cairn.modal.open('wizard-modal', $('#btn-add-source'));
  }
  function stopPoll() { if (poll) { clearInterval(poll); poll = null; } }
  function resetWait() { const w = $('#wz-wait'); w.className = 'waiting'; w.innerHTML = '<div class="spinner" aria-hidden="true"></div><strong>正在等待第一条日志…</strong><span class="muted" style="font-size:var(--fs-sm)">每 2 秒检查一次</span>'; }
  function closeWizard() { stopPoll(); Cairn.modal.close(modal); }

  $('#wz-scenarios').addEventListener('click', (e) => {
    const b = e.target.closest('[data-sc]'); if (!b) return; ctx.scenario = b.dataset.sc;
    modal.querySelectorAll('[data-sc]').forEach((x) => x.setAttribute('aria-pressed', String(x === b))); $('#wz-next').disabled = false;
  });
  modal.addEventListener('click', (e) => { if (e.target.closest('[data-wz-close]')) closeWizard(); });
  modal.addEventListener('cancel', stopPoll);
  modal.addEventListener('close', () => {
    stopPoll();
    $('#wz-code').textContent = '';
    ctx = {};
    render();
  });
  $('#wz-back').addEventListener('click', () => go(step - 1));
  $('#wz-next').addEventListener('click', async () => {
    if (step === 1) return go(2);
    if (step === 2) {
      const name = $('#wz-name').value.trim(), service = $('#wz-service').value.trim(); let bad = false;
      const set = (k, m) => { modal.querySelector(`[data-err=${k}]`).textContent = m; if (m) bad = true; };
      set('name', name ? '' : '请填写名称'); set('service', !service ? '请填写 service 名称' : /^[\w-]+$/.test(service) ? '' : '只能包含字母、数字、短横线和下划线');
      if (bad) { Cairn.toast({ title: '请先修正标出的字段', type: 'error' }); return; }
      const btn = $('#wz-next'); btn.disabled = true; btn.textContent = '正在创建…';
      $('#wz-back').disabled = true;
      const run = ctx, env = $('#wz-env').value;
      const r = await CairnDemo.createSource({ name, scenario: ctx.scenario, service, env });
      if (ctx !== run || !modal.open) return;
      Object.assign(ctx, { name, service, env, id: r.source.id });
      const [title, code] = COMMANDS[ctx.scenario]({ ...ctx, secret: r.secret }); $('#wz-code-title').textContent = title; $('#wz-code').textContent = code;
      go(3); return;
    }
    if (step === 3) { go(4); startPoll(); return; }
    if (step === 4) { closeWizard(); Cairn.toast({ title: '数据源已添加', message: ctx.name, type: 'success' }); }
  });
  function startPoll() {
    stopPoll(); resetWait(); const next = $('#wz-next'); next.disabled = true; const t0 = Date.now(), sim = $('#wz-sim-timeout').checked, limit = sim ? 10000 : 120000;
    const run = ctx;
    const tick = async () => {
      const waited = Date.now() - t0, r = await CairnDemo.firstLog(ctx.id, { simulateTimeout: sim, waitedMs: waited }), w = $('#wz-wait');
      if (ctx !== run || !modal.open || !poll) return;
      if (r.received) {
        stopPoll(); w.className = 'waiting is-ok'; w.innerHTML = `<span class="success-mark" style="display:inline-grid">${ico('check')}</span><strong>已收到第一条日志</strong><span class="mono" style="font-size:.8125rem">${esc(r.sample.level)} · ${esc(r.sample.service)} · ${esc(r.sample.message)}</span>`;
        next.disabled = false; next.textContent = '完成'; Cairn.toast({ title: '收到第一条日志', type: 'success' });
      } else if (waited >= limit) {
        stopPoll(); w.className = 'waiting is-bad'; w.innerHTML = `<strong>还没有收到日志</strong><ul class="checklist"><li>地址是否可达:从日志所在机器访问 Cairn 地址</li><li>token 是否完整复制,没有多余空格</li><li>日志所在机器的时钟是否偏差过大</li><li>防火墙或代理是否拦截了出站请求</li></ul><div class="cluster"><button class="btn btn--secondary btn--sm" type="button" id="wz-retry">重新检测</button><button class="btn btn--ghost btn--sm" type="button" data-wz-close>稍后再说</button></div>`;
        $('#wz-retry').addEventListener('click', () => { $('#wz-sim-timeout').checked = false; startPoll(); }); next.disabled = false; next.textContent = '先保存,稍后再测';
      }
    };
    poll = setInterval(tick, 2000); tick();
  }
  window.addEventListener('pagehide', stopPoll);
  $('#btn-add-source').addEventListener('click', openWizard);

  render().then(() => { if (new URLSearchParams(location.search).get('new')) { history.replaceState(null, '', location.pathname); openWizard(); } });
})();
