/* ==========================================================================
   Cairn 控制台原型的"假后端"
   - 函数的形状对应 docs/08-console-technical-design.md 第 11.3 节的控制面 API,
     以后换成真实 fetch 时,页面代码基本不用改。
   - 所有数据是示例。可变状态存在 localStorage(cairn-demo-state),
     完整密钥只存在内存里,从不落盘。
   - 不发起任何网络请求。
   ========================================================================== */
(() => {
  'use strict';
  const KEY = 'cairn-demo-state';
  const VERSION = 3;
  const MIN = 60e3, HOUR = 3600e3, DAY = 24 * HOUR;

  /* ---- 固定种子随机数 ---- */
  const rng = (seed) => () => { seed = (seed * 1664525 + 1013904223) % 4294967296; return seed / 4294967296; };
  const hexOf = (r, n) => Array.from({ length: n }, () => '0123456789abcdef'[Math.floor(r() * 16)]).join('');
  const delay = (v, ms) => new Promise((res) => setTimeout(() => res(v), ms == null ? 150 + Math.random() * 200 : ms));
  const clone = (o) => JSON.parse(JSON.stringify(o));
  const uid = (p) => p + '_' + Math.random().toString(36).slice(2, 8);

  /* ---- 初始状态 ---- */
  function seedState() {
    const now = Date.now();
    return {
      v: VERSION,
      sources: [
        { id: 'src_gw', name: 'api-gateway', scenario: 'k8s', service: 'api-gateway', env: 'production', created_at: now - 30 * DAY, last_seen_at: now - 4e3, ago_ms: 4e3, per24h: 1840000, parse_fail: 0.002 },
        { id: 'src_pay', name: 'payments', scenario: 'docker', service: 'payments', env: 'production', created_at: now - 22 * DAY, last_seen_at: now - 9e3, ago_ms: 9e3, per24h: 920000, parse_fail: 0.011 },
        { id: 'src_wk', name: 'worker', scenario: 'server', service: 'worker', env: 'production', created_at: now - 14 * DAY, last_seen_at: now - 2 * HOUR, ago_ms: 2 * HOUR, per24h: 310000, parse_fail: 0.0 },
        { id: 'src_auth', name: 'auth', scenario: 'otel', service: 'auth', env: 'staging', created_at: now - 6 * DAY, last_seen_at: now - 40 * MIN, ago_ms: 40 * MIN, per24h: 88000, parse_fail: 0.034 }
      ],
      keys: [
        { id: 'key_1', source_id: 'src_gw', type: 'write', name: 'api-gateway 写入', prefix: 'cairn_demo_w_a1f3', last4: '9c2e', scope: { services: ['api-gateway'] }, rate: 2000, status: 'active', created_at: now - 30 * DAY, expires_at: null, last_used_at: now - 4e3, used_ago_ms: 4e3, uses24h: 1840, source: '10.0.3.14' },
        { id: 'key_2', source_id: 'src_pay', type: 'write', name: 'payments 写入', prefix: 'cairn_demo_w_77be', last4: '41d0', scope: { services: ['payments'] }, rate: 1000, status: 'active', created_at: now - 22 * DAY, expires_at: null, last_used_at: now - 9e3, used_ago_ms: 9e3, uses24h: 920, source: '10.0.5.2' },
        { id: 'key_3', type: 'ai_read', name: 'Claude Code · 排障', prefix: 'cairn_demo_r_05ac', last4: 'be77', scope: { services: ['payments', 'api-gateway'], since_days: 7 }, rate: 60, status: 'active', created_at: now - 9 * DAY, expires_at: now + 21 * DAY, last_used_at: now - 3 * HOUR, used_ago_ms: 3 * HOUR, uses24h: 37, source: '203.0.113.8' },
        { id: 'key_4', type: 'write', name: '旧采集器(已替换)', prefix: 'cairn_demo_w_c0de', last4: '0a1b', scope: { services: ['worker'] }, rate: 500, status: 'revoked', created_at: now - 50 * DAY, expires_at: null, last_used_at: now - 20 * DAY, used_ago_ms: 20 * DAY, uses24h: 0, source: '10.0.7.7' }
      ],
      parsers: [
        { id: 'par_1', name: 'nginx 访问日志', kind: 'regex', spec: '^(?<ip>\\S+) \\S+ \\S+ \\[(?<time>[^\\]]+)\\] "(?<method>\\S+) (?<path>\\S+)[^"]*" (?<status>\\d{3}) (?<bytes>\\d+)', bound: 'api-gateway', version: 3, status: 'active', success: 0.998 },
        { id: 'par_2', name: 'auth logfmt', kind: 'logfmt', spec: '', bound: 'auth', version: 1, status: 'active', success: 0.966 }
      ],
      retention: { default_days: 30, overrides: { payments: 365, worker: 7 } },
      storage: { type: 'S3', bucket: 'acme-prod-logs', prefix: 'cairn/', region: 'ap-east-1', price_per_gb: 0.023 },
      deletions: [
        { id: 'del_1', predicate: { field: 'user_id', op: '=', value: 'u_4821', from: '2026-11-01', to: '2026-12-01' }, created_by: 'admin@example.com', created_at: now - 3 * DAY, matched_files: 18, matched_bytes: 2.4e9, fixed: 'completed' }
      ],
      audit: []
    };
  }
  function seedAudit(s) {
    const now = Date.now();
    const rows = [
      [3 * HOUR, 'ai_query', 'key_3', 'SELECT service, count(*) FROM logs WHERE level=\'ERROR\' GROUP BY service', 'Claude Code · 排障'],
      [3 * HOUR + 2 * MIN, 'ai_query', 'key_3', 'SELECT * FROM logs WHERE trace_id=\'110c5d56ac85bb32\'', 'Claude Code · 排障'],
      [5 * HOUR, 'key_rotate', 'key_2', '轮换 payments 写入,旧密钥宽限 24 小时', 'admin@example.com'],
      [1 * DAY, 'config', 'retention', 'payments 保留期 90 → 365 天', 'admin@example.com'],
      [2 * DAY, 'source_create', 'src_auth', '创建数据源 auth(OpenTelemetry)', 'admin@example.com'],
      [3 * DAY, 'deletion', 'del_1', '登记删除 user_id = u_4821(2026-11-01 至 2026-12-01)', 'admin@example.com'],
      [3 * DAY - 40 * MIN, 'deletion', 'del_1', '删除完成:重写 18 个文件', '系统'],
      [9 * DAY, 'key_create', 'key_3', '创建 AI 只读 key(payments、api-gateway,最近 7 天)', 'admin@example.com'],
      [20 * DAY, 'key_revoke', 'key_4', '吊销 旧采集器(已替换)', 'admin@example.com']
    ];
    s.audit = rows.map(([ago, type, obj, detail, actor], i) => ({ id: 'aud_' + i, ts: now - ago, type, object: obj, detail, actor }));
  }
  let state;
  function load() {
    try { const raw = localStorage.getItem(KEY); if (raw) { const s = JSON.parse(raw); if (s.v === VERSION) return s; } } catch (_) {}
    const s = seedState(); seedAudit(s); return s;
  }
  function save() { try { localStorage.setItem(KEY, JSON.stringify(state)); } catch (_) {} }
  /* 种子数据里的"最近收到/使用"是相对当前时间的,每次读取时重新计算,避免隔天打开全都变成"很久以前" */
  function refreshAges() {
    const now = Date.now();
    state.sources.forEach((x) => { if (x.ago_ms != null) x.last_seen_at = now - x.ago_ms; });
    state.keys.forEach((x) => {
      if (x.used_ago_ms != null) x.last_used_at = now - x.used_ago_ms;
      if (x.status === 'grace' && x.grace_until <= now) x.status = 'revoked';
      if (x.expires_at && x.expires_at <= now) x.status = 'revoked';
    });
  }
  state = load(); refreshAges(); save();

  function audit(type, object, detail, actor = 'admin@example.com') {
    state.audit.unshift({ id: uid('aud'), ts: Date.now(), type, object, detail, actor });
    state.audit = state.audit.slice(0, 200);
  }

  /* ---- 示例日志(相对"现在",固定种子) ---- */
  const SVC = ['api-gateway', 'payments', 'worker', 'auth'];
  let LOGS;
  function buildLogs() {
    const r = rng(20261214), now = Date.now(), out = [], TRACES = {};
    const pick = (a) => a[Math.floor(r() * a.length)];
    const normal = [
      ['api-gateway', 'INFO', () => `POST /v1/checkout 200 ${100 + Math.floor(r() * 90)}ms`],
      ['api-gateway', 'INFO', () => `GET /v1/cart 200 ${20 + Math.floor(r() * 40)}ms`],
      ['payments', 'INFO', () => `charge created id=ch_${hexOf(r, 6)}`],
      ['payments', 'WARN', () => `connection pool wait ${900 + Math.floor(r() * 900)}ms`],
      ['worker', 'INFO', () => 'job email.send done'],
      ['worker', 'DEBUG', () => 'poll queue=default size=3'],
      ['worker', 'WARN', () => 'retrying job email.send attempt=3'],
      ['auth', 'INFO', () => `token refreshed user=u_${100 + Math.floor(r() * 800)}`],
      ['auth', 'WARN', () => `rate limit near for ip 10.0.2.${Math.floor(r() * 250)}`]
    ];
    const burst = [
      ['payments', 'ERROR', () => 'connect timeout to postgres-primary after 5000ms'],
      ['payments', 'ERROR', () => 'connect timeout to postgres-primary after 5000ms'],
      ['payments', 'ERROR', () => `retry exhausted for charge ch_${hexOf(r, 6)}`],
      ['api-gateway', 'ERROR', () => 'POST /v1/checkout 500 upstream error'],
      ['api-gateway', 'WARN', () => `slow upstream payments ${1500 + Math.floor(r() * 600)}ms`]
    ];
    const N = 720;
    for (let i = 0; i < N; i++) {
      const t = i / N, ago = Math.max(0, (t + 0.035 * Math.sin(t * 41) + 0.02 * Math.sin(t * 13)) * DAY) + r() * 90e3;
      const inBurst = ago > 50 * MIN && ago < 80 * MIN;
      const [svc, lvl, msg] = pick(inBurst && r() < 0.72 ? burst : normal);
      const ts = now - ago, bucket = Math.floor(ago / (4 * MIN)); (TRACES[bucket] || (TRACES[bucket] = hexOf(r, 16))); const tid = TRACES[bucket], m = msg();
      out.push({
        id: 'log_' + hexOf(r, 8), ts, svc, lvl, msg: m,
        attrs: { trace_id: tid, host: `${svc}-${hexOf(r, 4)}`, region: 'ap-east-1', 'http.status': lvl === 'ERROR' ? 500 : 200, duration_ms: 20 + Math.floor(r() * 400), user_id: 'u_' + (100 + Math.floor(r() * 800)) }
      });
    }
    // Reconstruct the demo event from the receipt, without storing log bodies.
    for (const receipt of state.receipts || []) {
      out.push({ id: 'log_' + receipt.id, ts: receipt.time, svc: receipt.service, lvl: 'INFO',
        msg: 'hello cairn', attrs: { trace_id: 'demo_' + receipt.id } });
    }
    out.sort((a, b) => b.ts - a.ts);
    return out;
  }
  const logs = () => (LOGS || (LOGS = buildLogs()));

  /* ---- 工具 ---- */
  const randomSecret = (type) => {
    const a = new Uint8Array(20); (crypto || window.msCrypto).getRandomValues(a);
    const body = Array.from(a, (b) => b.toString(16).padStart(2, '0')).join('');
    return `cairn_demo_${type === 'write' ? 'w' : 'r'}_${body}`;
  };
  const statusOfSource = (s) => { const ago = Date.now() - s.last_seen_at; return ago < 5 * MIN ? 'ok' : ago < 6 * HOUR ? 'idle' : 'bad'; };
  const DEL_STAGES = ['registered', 'hidden', 'rewriting', 'completed'];
  const delStatus = (d) => {
    if (d.fixed) return d.fixed;
    const t = (Date.now() - d.created_at) / 1000;
    return t < 3 ? 'registered' : t < 8 ? 'hidden' : t < 16 ? 'rewriting' : 'completed';
  };

  /* ---- 对外 API ---- */
  const API = {
    DEL_STAGES,
    services() {
      return [...new Set([...SVC, ...state.sources.map(s => s.service), ...(state.receipts || []).map(r => r.service)])].filter(name => /^[\w-]+$/.test(name));
    },
    reset() { localStorage.removeItem(KEY); state = seedState(); seedAudit(state); save(); LOGS = null; },

    /* 概览与用量 */
    async overview() {
      refreshAges();
      const srcs = state.sources.map((s) => ({ ...s, status: statusOfSource(s) }));
      const errors24 = logs().filter((l) => l.lvl === 'ERROR').length;
      const series = Array.from({ length: 24 }, (_, i) => {
        const base = 70000 + 25000 * Math.sin((i - 6) / 24 * Math.PI * 2); return { t: Date.now() - (23 - i) * HOUR, n: Math.round(base + (i * 7919) % 9000) };
      });
      const total = series.reduce((a, b) => a + b.n, 0);
      return delay({ sources: srcs, errors24, series, total24: total, usage: await API.usageNow(0), audit: clone(state.audit.slice(0, 5)) });
    },
    async usageNow(ms) {
      const raw = 412e9, comp = 31e9;
      return delay({ raw_bytes: raw, compressed_bytes: comp, files: 2840, ratio: raw / comp, est_cost: (comp / 1e9) * state.storage.price_per_gb }, ms);
    },
    async usage() {
      const base = await API.usageNow(0);
      const trend = Array.from({ length: 30 }, (_, i) => ({ t: Date.now() - (29 - i) * DAY, gb: +(18 + i * 0.44 + Math.sin(i / 3) * 0.6).toFixed(2) }));
      return delay({ ...base, trend });
    },

    /* 数据源 */
    async listSources() { refreshAges(); return delay(state.sources.map((s) => ({ ...s, status: statusOfSource(s) }))); },
    async createSource({ name, scenario, service, env }) {
      const secret = randomSecret('write');
      const s = { id: uid('src'), name, scenario, service, env, created_at: Date.now(), last_seen_at: 0, per24h: 0, parse_fail: 0 };
      const k = { id: uid('key'), type: 'write', name: `${name} 写入`, prefix: secret.slice(0, 18), last4: secret.slice(-4), scope: { services: [service] }, rate: 1000, status: 'active', created_at: Date.now(), expires_at: null, last_used_at: 0, uses24h: 0, source: '-' };
      k.source_id = s.id;
      state.sources.unshift(s); state.keys.unshift(k);
      audit('source_create', s.id, `创建数据源 ${name}(${scenario})`); save();
      return delay({ source: clone(s), secret });
    },
    async firstLog(id, { simulateTimeout = false, waitedMs = 0 } = {}) {
      const s = state.sources.find((x) => x.id === id);
      const ready = !simulateTimeout && waitedMs >= 6000;
      if (ready && s && !s.last_seen_at) {
        s.last_seen_at = Date.now();
        s.per24h = 1;
        state.receipts = [{ id, time: s.last_seen_at, service: s.service }, ...(state.receipts || [])].slice(0, 100);
        LOGS = null;
        save();
      }
      return delay({ received: ready, received_at: ready ? Date.now() : null, sample: ready ? { level: 'INFO', service: s ? s.service : '', message: 'hello cairn' } : null }, 200);
    },
    async deleteSource(id) {
      const s = state.sources.find((x) => x.id === id);
      state.sources = state.sources.filter((x) => x.id !== id);
      if (s) {
        for (const key of state.keys) {
          if (key.source_id !== id || key.status === 'revoked') continue;
          key.status = 'revoked';
          audit('key_revoke', key.id, `吊销 ${key.name}`);
        }
        audit('source_delete', id, `删除数据源 ${s.name}(不删除已写入的日志)`);
      }
      save(); return delay({ ok: true });
    },

    /* 密钥 */
    async listKeys() { refreshAges(); return delay(clone(state.keys)); },
    async createKey({ type, name, services, since_days, rate, expires_at }) {
      const secret = randomSecret(type);
      const k = { id: uid('key'), type, name, prefix: secret.slice(0, 18), last4: secret.slice(-4), scope: { services, since_days: since_days || null }, rate, status: 'active', created_at: Date.now(), expires_at: expires_at || null, last_used_at: 0, uses24h: 0, source: '-' };
      state.keys.unshift(k);
      audit('key_create', k.id, `创建 ${type === 'write' ? '写入 token' : 'AI 只读 key'} ${name}(范围:${services.length ? services.join('、') : '全部'}${since_days ? `,最近 ${since_days} 天` : ''})`);
      save(); return delay({ key: clone(k), secret });
    },
    async rotateKey(id, graceHours = 24) {
      const old = state.keys.find((k) => k.id === id); if (!old) return delay({ error: 'NOT_FOUND' });
      const secret = randomSecret(old.type);
      old.status = 'grace'; old.grace_until = Date.now() + graceHours * HOUR;
      const nk = { ...old, id: uid('key'), prefix: secret.slice(0, 18), last4: secret.slice(-4), status: 'active', created_at: Date.now(), last_used_at: 0, uses24h: 0, rotated_from: id, grace_until: null };
      state.keys.unshift(nk);
      audit('key_rotate', id, `轮换 ${old.name},旧密钥宽限 ${graceHours} 小时`); save();
      return delay({ key: clone(nk), secret });
    },
    async revokeKey(id) {
      const k = state.keys.find((x) => x.id === id); if (k) { k.status = 'revoked'; audit('key_revoke', id, `吊销 ${k.name}`); save(); }
      return delay({ ok: true });
    },

    /* 日志检索 */
    async searchLogs({ from, to, q = '', levels = ['ERROR', 'WARN', 'INFO', 'DEBUG'], services = [], limit = 100, offset = 0, filters = [] }) {
      if (!from || !to) return delay({ error: { code: 'TIME_RANGE_REQUIRED', message: '必须指定时间范围', hint: '选择 15 分钟、1 小时或 24 小时' } });
      const started = performance.now(), lc = q.toLowerCase();
      const all = logs().filter((l) => l.ts >= from && l.ts <= to && levels.includes(l.lvl) && (!services.length || services.includes(l.svc)) &&
        (!lc || (l.msg + ' ' + l.svc).toLowerCase().includes(lc)) &&
        filters.every((f) => String(l.attrs[f.field] ?? '') === String(f.value)));
      const N = 36, span = (to - from) / N, hist = Array.from({ length: N }, (_, i) => ({ from: from + i * span, to: from + (i + 1) * span, n: 0, err: false }));
      all.forEach((l) => { const b = hist[Math.min(N - 1, Math.floor((l.ts - from) / span))]; b.n++; if (l.lvl === 'ERROR') b.err = true; });
      const scannedMB = Math.max(0.2, ((to - from) / DAY) * 38 * (services.length ? services.length / 4 : 1));
      const sql = buildSql({ q, levels, services, filters, limit });
      return { total: all.length, rows: all.slice(offset, offset + limit), hist,
        scanned_bytes: scannedMB * 1e6, took_ms: Math.ceil(performance.now() - started), sql,
        time_range: { from: new Date(from).toISOString(), to: new Date(to).toISOString() } };
    },
    async traceLogs(traceId) { return delay(logs().filter((l) => l.attrs.trace_id === traceId).slice(0, 50), 120); },

    /* 解析规则 */
    async listParsers() { return delay(clone(state.parsers)); },
    async detect(lines) {
      const ls = lines.filter((l) => l.trim()); if (!ls.length) return delay({ kind: 'unknown', confidence: 0 }, 80);
      const asJson = ls.filter((l) => { try { return typeof JSON.parse(l) === 'object'; } catch (_) { return false; } }).length / ls.length;
      const asLogfmt = ls.filter((l) => /(^|\s)\w+=("[^"]*"|\S+)/.test(l) && !l.startsWith('{')).length / ls.length;
      const asNginx = ls.filter((l) => NGINX.test(l)).length / ls.length;
      const best = [['json', asJson], ['nginx', asNginx], ['logfmt', asLogfmt]].sort((a, b) => b[1] - a[1])[0];
      return delay(best[1] >= 0.5 ? { kind: best[0], confidence: best[1] } : { kind: 'unknown', confidence: best[1] }, 120);
    },
    async preview({ kind, spec, lines }) { return delay(lines.filter((l) => l.trim()).map((l) => parseLine(kind, spec, l)), 100); },
    async backtest({ kind, spec, lines }) {
      // 用一批示例原文来回测,成功率由规则对这批样本的真实命中决定;正则规则用用户贴的样本
      const sample = kind === 'regex' && lines && lines.length ? lines : (BACKTEST_SAMPLES[kind] || BACKTEST_SAMPLES.any);
      const res = sample.map((l) => parseLine(kind, spec, l)); const ok = res.filter((r) => r.ok).length;
      return delay({ total: sample.length, ok, success: ok / sample.length }, 900);
    },
    async saveParser({ name, kind, spec, bound, success }) {
      const p = { id: uid('par'), name, kind, spec, bound, version: 1, status: 'active', success }; state.parsers.unshift(p);
      audit('config', p.id, `启用解析规则 ${name}(绑定 ${bound},回测成功率 ${(success * 100).toFixed(1)}%)`); save(); return delay(clone(p));
    },
    async toggleParser(id) { const p = state.parsers.find((x) => x.id === id); if (p) { p.status = p.status === 'active' ? 'disabled' : 'active'; audit('config', id, `${p.status === 'active' ? '启用' : '停用'}解析规则 ${p.name}`); save(); } return delay({ ok: true }); },

    /* 存储与留存 */
    async storage() {
      return delay({ ...state.storage, wal_backlog_mb: 3.2, last_upload_at: Date.now() - 42e3, disk_used_gb: 1.1, disk_total_gb: 20, wal_ok: true });
    },
    async testStorage(mode = 'ok') {
      const errs = { denied: ['ACCESS_DENIED', '没有权限访问这个桶', '检查凭证对应的角色是否有 s3:GetObject、PutObject、ListBucket 权限'], nobucket: ['NO_SUCH_BUCKET', '桶不存在', '确认桶名和区域是否正确'], network: ['NETWORK', '无法连接到对象存储', '检查网络、代理和端点地址'] };
      return delay(mode === 'ok' ? { ok: true, latency_ms: 48 } : { ok: false, code: errs[mode][0], message: errs[mode][1], hint: errs[mode][2] }, 700);
    },
    async retention() { return delay(clone(state.retention)); },
    async retentionDryRun({ scope, days }) {
      const current = scope === 'default' ? state.retention.default_days : (state.retention.overrides[scope] ?? state.retention.default_days);
      if (days >= current) return delay({ partitions: 0, bytes: 0 }, 120);
      const perDayGB = scope === 'default' ? 1.0 : { payments: 0.35, 'api-gateway': 0.5, worker: 0.12, auth: 0.05 }[scope] || 0.2;
      const lost = Math.max(0, Math.min(current, 400) - days);
      return delay({ partitions: lost * 24, bytes: lost * perDayGB * 1e9 }, 200);
    },
    async setRetention({ scope, days }) {
      if (scope === 'default') state.retention.default_days = days; else state.retention.overrides[scope] = days;
      audit('config', 'retention', `${scope === 'default' ? '默认' : scope} 保留期改为 ${days} 天`); save(); return delay({ ok: true });
    },
    async removeOverride(scope) { delete state.retention.overrides[scope]; audit('config', 'retention', `${scope} 恢复默认保留期`); save(); return delay({ ok: true }); },

    /* 删除与审计 */
    async estimateDeletion({ field, value, from, to }) {
      const indexed = ['user_id', 'trace_id'].includes(field);
      const hits = logs().filter((l) => String(l.attrs[field] ?? '') === String(value)).length;
      return delay({ matched_files: indexed ? 6 + (hits % 9) : 140 + (hits % 60), matched_bytes: (indexed ? 0.9 : 18.5) * 1e9, indexed, sample_rows: hits }, 600);
    },
    async createDeletion(p) {
      const d = { id: uid('del'), predicate: p, created_by: 'admin@example.com', created_at: Date.now(), matched_files: p.matched_files, matched_bytes: p.matched_bytes };
      state.deletions.unshift(d);
      audit('deletion', d.id, `登记删除 ${p.field} = ${p.value}(${p.from} 至 ${p.to})`); save(); return delay(clone(d));
    },
    async listDeletions() { return delay(state.deletions.map((d) => ({ ...clone(d), status: delStatus(d) }))); },
    async audit({ type = '', from = 0, to = Infinity, q = '' } = {}) {
      return delay(state.audit.filter((a) => (!type || a.type === type) && a.ts >= from && a.ts <= to && (!q || (a.detail + a.actor).toLowerCase().includes(q.toLowerCase()))).map(clone), 160);
    },
    logsForTraces: logs
  };

  /* ---- 解析器实现(小而真实:对样本行实际运行) ---- */
  const NGINX = /^(\S+) \S+ \S+ \[([^\]]+)\] "(\S+) (\S+)[^"]*" (\d{3}) (\d+)/;
  const gen = (n, f, bad) => Array.from({ length: n }, (_, i) => (i === 7 && bad ? 'malformed line' : f(i)));
  const BACKTEST_SAMPLES = {
    nginx: gen(40, (i) => `10.0.0.${i % 250} - - [14/Dec/2026:10:00:${String(i % 60).padStart(2, '0')} +0800] "GET /v1/items/${i} HTTP/1.1" ${i % 9 === 0 ? 500 : 200} ${100 + i}`, true),
    logfmt: gen(40, (i) => `level=${['info', 'warn', 'error'][i % 3]} msg="event ${i}" ms=${i * 7}`, true),
    json: gen(40, (i) => JSON.stringify({ level: 'info', msg: 'event ' + i, n: i }), true),
    any: ['a b c']
  };
  function parseLine(kind, spec, line) {
    try {
      if (kind === 'json') { const o = JSON.parse(line); return typeof o === 'object' && o ? { ok: true, raw: line, fields: flat(o) } : { ok: false, raw: line, error: '不是 JSON 对象' }; }
      if (kind === 'logfmt') {
        const f = {}; const re = /(\w[\w.]*)=("([^"]*)"|\S+)/g; let m; while ((m = re.exec(line))) f[m[1]] = m[3] != null ? m[3] : m[2];
        return Object.keys(f).length ? { ok: true, raw: line, fields: f } : { ok: false, raw: line, error: '没有 key=value' };
      }
      if (kind === 'nginx') { const m = NGINX.exec(line); return m ? { ok: true, raw: line, fields: { ip: m[1], time: m[2], method: m[3], path: m[4], status: m[5], bytes: m[6] } } : { ok: false, raw: line, error: '不匹配 nginx 格式' }; }
      if (kind === 'regex') {
        const m = new RegExp(spec).exec(line);
        if (!m) return { ok: false, raw: line, error: '正则不匹配' };
        return { ok: true, raw: line, fields: m.groups ? { ...m.groups } : Object.fromEntries(m.slice(1).map((v, i) => ['g' + (i + 1), v])) };
      }
      return { ok: false, raw: line, error: '未知格式' };
    } catch (e) { return { ok: false, raw: line, error: kind === 'regex' ? '正则无效:' + e.message : e.message }; }
  }
  function flat(o, p = '', out = {}) { Object.entries(o).forEach(([k, v]) => { const key = p ? p + '.' + k : k; v && typeof v === 'object' && !Array.isArray(v) ? flat(v, key, out) : (out[key] = String(v)); }); return out; }

  /* ---- 等价 SQL ---- */
  function buildSql({ q, levels, services, filters, limit }) {
    const w = [];
    if (levels.length && levels.length < 4) w.push(`level IN (${levels.map((l) => `'${l}'`).join(', ')})`);
    if (services.length) w.push(`service IN (${services.map((s) => `'${s}'`).join(', ')})`);
    if (q) w.push(`message ILIKE '%${q.replace(/'/g, "''")}%'`);
    filters.forEach((f) => w.push(`json_extract_string(attributes, '$.${f.field}') = '${String(f.value).replace(/'/g, "''")}'`));
    return `SELECT timestamp, level, service, message, attributes\nFROM logs${w.length ? '\nWHERE ' + w.join('\n  AND ') : ''}\nORDER BY timestamp DESC\nLIMIT ${limit}`;
  }

  window.CairnDemo = API;
})();
