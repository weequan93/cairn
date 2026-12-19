/* ==========================================================================
   控制台外壳与共享工具 —— window.CairnApp
   在 main.js 之前加载:先把侧栏、顶栏搭好,main.js 再绑定主题切换等事件。
   页面只需要提供 <body data-app-page="..."> 和 <main id="main">。
   ========================================================================== */
(() => {
  'use strict';
  const $ = (s, r = document) => r.querySelector(s);
  const ico = (n) => `<svg class="i" aria-hidden="true"><use href="#i-${n}"/></svg>`;

  /* ---------- 通用工具 ---------- */
  const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  const bytes = (n) => { if (n == null) return '-'; const u = ['B', 'KB', 'MB', 'GB', 'TB']; let i = 0; while (n >= 1000 && i < u.length - 1) { n /= 1000; i++; } return (n >= 100 || i === 0 ? n.toFixed(0) : n.toFixed(1)) + ' ' + u[i]; };
  const num = (n) => Number(n).toLocaleString('en-US');
  const pad = (n) => String(n).padStart(2, '0');
  const clock = (t) => { const d = new Date(t); return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`; };
  const stamp = (t) => { const d = new Date(t); return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`; };
  const ago = (t) => {
    if (!t) return '从未';
    const s = Math.max(0, (Date.now() - t) / 1000);
    if (s < 60) return `${Math.round(s)} 秒前`; if (s < 3600) return `${Math.round(s / 60)} 分钟前`;
    if (s < 86400) return `${Math.round(s / 3600)} 小时前`; return `${Math.round(s / 86400)} 天前`;
  };
  const SCENARIOS = { server: '服务器', docker: 'Docker', k8s: 'Kubernetes', otel: 'OpenTelemetry', http: 'HTTP / curl', loki: '已有 Loki / Fluent Bit' };

  /* ---------- 侧栏结构 ---------- */
  const NAV = [
    { id: 'overview', href: 'index.html', icon: 'layers', label: '概览' },
    { id: 'sources', href: 'sources.html', icon: 'database', label: '数据源' },
    { id: 'logs', href: 'logs.html', icon: 'search', label: '日志' },
    { id: 'keys', href: 'keys.html', icon: 'lock', label: '密钥' },
    { id: 'parsers', href: 'parsers.html', icon: 'filter', label: '解析规则' },
    { id: 'storage', href: 'storage.html', icon: 'box', label: '存储与留存' },
    { id: 'compliance', href: 'compliance.html', icon: 'shield', label: '合规与审计' }
  ];

  function buildShell() {
    const page = document.body.dataset.appPage;
    const main = $('#main'); if (!main) return;
    document.body.classList.add('app-body');
    const root = document.createElement('div'); root.className = 'app'; root.id = 'app';
    root.innerHTML = `
      <aside class="app__side" id="app-side" aria-label="控制台导航">
        <button class="icon-btn app__menu-btn" type="button" data-side-close aria-label="关闭导航">${ico('x')}</button>
        <a class="brand" href="../index.html" aria-label="Cairn 控制台，返回官网">
          <svg class="brand__mark" viewBox="0 0 32 32" aria-hidden="true"><rect x="3" y="20" width="26" height="9" rx="4.5" fill="currentColor" opacity=".9"/><rect x="7" y="11.5" width="18" height="7" rx="3.5" fill="currentColor" opacity=".6"/><rect x="11.5" y="4" width="9" height="6" rx="3" fill="var(--accent)"/></svg>
          Cairn<span class="brand__cn">控制台</span>
        </a>
        <nav class="side-nav" aria-label="主导航">
          <div class="side-nav__label">管理</div>
          ${NAV.map((n) => `<a class="side-link" href="${n.href}"${n.id === page ? ' aria-current="page"' : ''}>${ico(n.icon)}${n.label}</a>`).join('')}
        </nav>
        <div class="app__side-foot">
          <strong style="color:var(--text-muted)">原型版本</strong>
          <span>所有数据都是示例。设计见 <a href="../docs/08-console-technical-design.html">技术设计文档</a>。</span>
          <a href="../index.html">← 返回官网</a>
        </div>
      </aside>
      <div class="app__scrim" data-side-close></div>
      <div class="app__main">
        <div class="demo-bar" role="note">${ico('info')}<span><strong>演示数据:</strong>这里的所有内容都是示例,操作不会产生真实影响。</span></div>
        <header class="app__top">
          <button class="icon-btn app__menu-btn" type="button" data-side-open aria-label="打开导航" aria-expanded="false" aria-controls="app-side">${ico('menu')}</button>
          <span class="project-pill"><span class="dot" style="color:var(--success)"></span>acme-prod <span class="badge">演示项目</span></span>
          <span class="spacer"></span>
          <button class="icon-btn theme-toggle" type="button" data-theme-toggle aria-label="切换主题"><svg class="i icon-sun"><use href="#i-sun"/></svg><svg class="i icon-moon"><use href="#i-moon"/></svg></button>
          <div class="help-menu" id="help-menu">
            <button class="icon-btn" type="button" data-help-toggle aria-label="帮助与演示设置" aria-haspopup="true" aria-expanded="false">${ico('info')}</button>
            <div class="help-menu__panel" role="menu">
              <a role="menuitem" href="../product.html">产品说明</a>
              <a role="menuitem" href="../docs/07-console-requirements.html">控制台需求文档</a>
              <button role="menuitem" type="button" data-demo-reset>重置演示数据</button>
            </div>
          </div>
        </header>
      </div>`;
    main.classList.add('app__content');
    document.body.prepend(root);
    $('.app__main', root).appendChild(main);
    const skip = document.createElement('a'); skip.className = 'skip-link'; skip.href = '#main'; skip.textContent = '跳到主要内容'; document.body.prepend(skip);

    /* 侧栏抽屉(手机) */
    const small = matchMedia('(max-width: 64em)');
    const menu = $('[data-side-open]');
    const toggleSide = (show) => {
      // In WebKit the menu can be visible before the media query event fires.
      const narrow = menu.getClientRects().length > 0;
      const open = narrow && show;
      const wasOpen = root.classList.contains('is-side-open');
      root.classList.toggle('is-side-open', open);
      menu.setAttribute('aria-expanded', String(open));
      $('.app__main').inert = skip.inert = open;
      $('#app-side').inert = narrow && !open;
      document.documentElement.style.overflow = open ? 'hidden' : '';
      if (open && !wasOpen) $('#app-side button[data-side-close]').focus();
      else if (!open && wasOpen && narrow) menu.focus();
    };
    toggleSide(false);
    small.addEventListener('change', () => toggleSide(root.classList.contains('is-side-open')));
    root.addEventListener('click', (e) => {
      if (e.target.closest('[data-side-open]')) toggleSide(true);
      else if (e.target.closest('[data-side-close], .side-link')) toggleSide(false);
    });
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape' && root.classList.contains('is-side-open')) toggleSide(false);
    });

    /* 帮助菜单 */
    const help = $('#help-menu');
    const toggleHelp = (open) => {
      help.classList.toggle('is-open', open);
      $('[data-help-toggle]', help).setAttribute('aria-expanded', String(open));
    };
    help.addEventListener('click', (e) => {
      const t = e.target.closest('[data-help-toggle]');
      if (t) { toggleHelp(!help.classList.contains('is-open')); return; }
      if (e.target.closest('[data-demo-reset]')) {
        toggleHelp(false);
        $('[data-help-toggle]', help).focus();
        confirmDialog({ title: '重置演示数据?', body: '新建的数据源、密钥、规则和删除请求会被清除,恢复到初始示例。', confirmText: '重置', danger: true }).then((ok) => { if (ok) { window.CairnDemo.reset(); Cairn.toast({ title: '演示数据已重置', type: 'success' }); setTimeout(() => location.reload(), 500); } });
      }
    });
    document.addEventListener('click', (e) => { if (!help.contains(e.target)) toggleHelp(false); });
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape' && help.classList.contains('is-open')) {
        toggleHelp(false);
        $('[data-help-toggle]', help).focus();
      }
    });
  }

  /* ---------- 动态弹窗 ---------- */
  let dlgSeq = 0;
  function makeDialog({ title, desc = '', body = '', foot = '', wide = false }) {
    const id = 'dyn-dlg-' + (++dlgSeq);
    const dlg = document.createElement('dialog'); dlg.className = 'modal'; dlg.id = id; dlg.setAttribute('aria-labelledby', id + '-t');
    dlg.innerHTML = `<div class="modal__panel${wide ? ' modal__panel--wide' : ''}">
      <div class="modal__head"><div><h3 id="${id}-t">${esc(title)}</h3>${desc ? `<p>${desc}</p>` : ''}</div><button class="icon-btn" type="button" data-dlg-cancel aria-label="关闭">${ico('x')}</button></div>
      ${body}<div class="modal__foot">${foot}</div></div>`;
    document.body.appendChild(dlg);
    dlg.addEventListener('click', (e) => { if (e.target === dlg) e.stopPropagation(); }); // 阻止 main.js 的通用遮罩关闭
    dlg.addEventListener('cancel', (e) => { e.preventDefault(); dlg.dispatchEvent(new CustomEvent('dismiss')); });
    return dlg;
  }
  function destroy(dlg) { Cairn.modal.close(dlg); setTimeout(() => dlg.remove(), 320); }

  /** 确认弹窗,返回 Promise<boolean>。危险操作的按钮用动词。 */
  function confirmDialog({ title, body, confirmText = '确认', cancelText = '取消', danger = false }) {
    return new Promise((resolve) => {
      const dlg = makeDialog({ title, body: `<p class="muted" style="font-size:var(--fs-sm)">${body}</p>`, foot: `<button class="btn btn--ghost" type="button" data-dlg-cancel>${esc(cancelText)}</button><button class="btn ${danger ? 'btn--danger' : 'btn--primary'}" type="button" data-dlg-ok>${esc(confirmText)}</button>` });
      let done = false; const fin = (v) => { if (done) return; done = true; destroy(dlg); resolve(v); };
      dlg.addEventListener('click', (e) => { if (e.target.closest('[data-dlg-ok]')) fin(true); else if (e.target.closest('[data-dlg-cancel]') || e.target === dlg) fin(false); });
      dlg.addEventListener('dismiss', () => fin(false));
      Cairn.modal.open(dlg.id);
    });
  }

  /** 一次性密钥弹窗:必须勾选"我已保存"才能关闭。完整密钥只存在于这个弹窗的 DOM 中。 */
  function secretDialog({ title, secret, note }) {
    return new Promise((resolve) => {
      const dlg = makeDialog({
        title, wide: true,
        desc: note || '完整密钥只显示这一次。关闭后只能看到前缀和末 4 位,丢失后只能轮换。',
        body: `<div class="callout callout--warn">${ico('alert')}<p>这是<strong>演示用的示例密钥</strong>,不具备任何真实效力。真实产品里,服务端只保存它的哈希。</p></div>
               <div class="secret-box"><span id="${'sec-' + dlgSeq}">${esc(secret)}</span><button class="btn btn--secondary btn--sm" type="button" data-dlg-copy>复制</button></div>
               <label class="check-row"><input type="checkbox" data-dlg-saved> 我已经把它保存到安全的地方</label>`,
        foot: `<button class="btn btn--primary" type="button" data-dlg-done disabled>完成</button>`
      });
      const done = $('[data-dlg-done]', dlg), chk = $('[data-dlg-saved]', dlg);
      chk.addEventListener('change', () => { done.disabled = !chk.checked; });
      dlg.addEventListener('click', (e) => {
        if (e.target.closest('[data-dlg-copy]')) Cairn.copy(secret, '密钥已复制');
        if (e.target.closest('[data-dlg-done], [data-dlg-cancel]') || e.target === dlg) finish();
      });
      function finish() {
        if (!chk.checked) return Cairn.toast({ title: '请先确认已保存密钥', message: '关闭后将无法再次查看完整密钥', type: 'warning' });
        $('.secret-box span', dlg).textContent = '';
        destroy(dlg);
        resolve(true);
      }
      dlg.addEventListener('dismiss', finish);
      Cairn.modal.open(dlg.id);
    });
  }

  /* ---------- 内联 SVG 折线面积图 ---------- */
  function areaChart(el, points, { fmt = (v) => v, label = (p) => p.label } = {}) {
    const W = 640, H = 180, P = { l: 8, r: 8, t: 14, b: 22 };
    const max = Math.max(...points.map((p) => p.v)) * 1.1 || 1;
    const x = (i) => P.l + (i / (points.length - 1)) * (W - P.l - P.r), y = (v) => P.t + (1 - v / max) * (H - P.t - P.b);
    const line = points.map((p, i) => `${i ? 'L' : 'M'}${x(i).toFixed(1)},${y(p.v).toFixed(1)}`).join(' ');
    const area = `${line} L${x(points.length - 1)},${H - P.b} L${x(0)},${H - P.b} Z`;
    const grid = [0.25, 0.5, 0.75].map((g) => `<line class="grid-line" x1="${P.l}" x2="${W - P.r}" y1="${P.t + g * (H - P.t - P.b)}" y2="${P.t + g * (H - P.t - P.b)}"/>`).join('');
    const ticks = [0, Math.floor(points.length / 2), points.length - 1].map((i) => `<text class="axis-text" x="${x(i)}" y="${H - 6}" text-anchor="${i === 0 ? 'start' : i === points.length - 1 ? 'end' : 'middle'}">${esc(points[i].tick || '')}</text>`).join('');
    el.innerHTML = `<div class="chart-wrap"><svg class="chart" viewBox="0 0 ${W} ${H}" role="img" aria-label="趋势图"><defs><linearGradient id="chart-grad" x1="0" x2="0" y1="0" y2="1"><stop offset="0" stop-color="var(--accent)" stop-opacity=".28"/><stop offset="1" stop-color="var(--accent)" stop-opacity="0"/></linearGradient></defs>${grid}<path class="area" d="${area}"/><path class="line" d="${line}" pathLength="1" style="stroke-dasharray:1;stroke-dashoffset:1;animation:draw 1.1s var(--ease-out) forwards"/><circle class="dot-hover" r="4.5" cx="-10" cy="-10"/>${ticks}</svg><div class="chart-tip"></div></div>`;
    const svg = $('svg', el), dot = $('.dot-hover', el), tip = $('.chart-tip', el);
    svg.addEventListener('pointermove', (e) => {
      const r = svg.getBoundingClientRect(), i = Math.max(0, Math.min(points.length - 1, Math.round(((e.clientX - r.left) / r.width * W - P.l) / (W - P.l - P.r) * (points.length - 1))));
      dot.setAttribute('cx', x(i)); dot.setAttribute('cy', y(points[i].v));
      tip.textContent = `${label(points[i])} · ${fmt(points[i].v)}`; tip.style.left = (x(i) / W * 100) + '%'; tip.style.top = (y(points[i].v) / H * 100) + '%'; tip.classList.add('is-on');
    });
    svg.addEventListener('pointerleave', () => { tip.classList.remove('is-on'); dot.setAttribute('cx', -10); });
  }

  /* 骨架屏 */
  const skeletonRows = (n = 4) => Array.from({ length: n }, () => '<div class="skeleton" style="height:2.5rem;margin:var(--space-3) var(--space-5)"></div>').join('');

  window.CairnApp = { $, esc, ico, bytes, num, clock, stamp, ago, SCENARIOS, confirmDialog, secretDialog, makeDialog, destroyDialog: destroy, areaChart, skeletonRows };

  buildShell(); // 脚本放在 body 末尾,此时 DOM 已解析完,必须赶在 main.js 绑定事件之前搭好外壳
})();
