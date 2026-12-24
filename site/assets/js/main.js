/* ==========================================================================
   Cairn 站点脚本(无依赖)
   模块:图标 · 主题 · 导航 · 滚动显现 · 数字滚动 · Toast · 弹窗 · 复制
         · 标签页 · 终端演示 · 目录高亮 · 候补名单表单
   对外暴露:window.Cairn = { toast, modal, copy, icon }
   ========================================================================== */
(() => {
  'use strict';

  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
  const reduceMotion = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

  /* ---------- 图标(单一来源:运行时注入 SVG sprite) ---------- */
  const ICONS = {
    bolt: '<path d="M13 2 4 14h7l-1 8 9-12h-7l1-8z"/>',
    database: '<ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v14c0 1.7 3.6 3 8 3s8-1.3 8-3V5"/><path d="M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3"/>',
    sparkle: '<path d="m12 3 1.8 5.2L19 10l-5.2 1.8L12 17l-1.8-5.2L5 10l5.2-1.8L12 3z"/><path d="m19 16 .7 2 2 .7-2 .7-.7 2-.7-2-2-.7 2-.7.7-2z"/>',
    shield: '<path d="m12 3 8 3v6c0 4.5-3.2 8-8 9-4.8-1-8-4.5-8-9V6l8-3z"/><path d="m9 12 2 2 4-4"/>',
    layers: '<path d="m12 3 9 5-9 5-9-5 9-5z"/><path d="m3 12.5 9 5 9-5"/><path d="m3 17 9 5 9-5"/>',
    terminal: '<rect x="3" y="4" width="18" height="16" rx="2"/><path d="m7 9 3 3-3 3"/><path d="M13 15h4"/>',
    search: '<circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/>',
    copy: '<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V6a2 2 0 0 1 2-2h9"/>',
    check: '<path d="m5 12.5 4.5 4.5L19 7"/>',
    x: '<path d="m6 6 12 12M18 6 6 18"/>',
    info: '<circle cx="12" cy="12" r="9"/><path d="M12 11v5M12 8h.01"/>',
    alert: '<path d="m12 3 10 18H2L12 3z"/><path d="M12 10v4M12 17.5h.01"/>',
    sun: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/>',
    moon: '<path d="M20 14.5A8 8 0 0 1 9.5 4a8 8 0 1 0 10.5 10.5z"/>',
    menu: '<path d="M4 7h16M4 12h16M4 17h16"/>',
    arrow: '<path d="M5 12h14M13 6l6 6-6 6"/>',
    cloud: '<path d="M7 18a4 4 0 0 1-.5-8A5.5 5.5 0 0 1 17 8.5 4.5 4.5 0 0 1 17 18H7z"/>',
    cpu: '<rect x="6" y="6" width="12" height="12" rx="2"/><rect x="9.5" y="9.5" width="5" height="5"/><path d="M9 2v3M15 2v3M9 19v3M15 19v3M2 9h3M2 15h3M19 9h3M19 15h3"/>',
    lock: '<rect x="5" y="11" width="14" height="10" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/>',
    box: '<path d="m21 8-9-5-9 5v8l9 5 9-5V8z"/><path d="m3 8 9 5 9-5M12 13v8"/>',
    replay: '<path d="M3 12a9 9 0 1 0 3-6.7"/><path d="M3 4v5h5"/>',
    clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
    filter: '<path d="M3 5h18l-7 8v6l-4-2v-4L3 5z"/>',
    external: '<path d="M14 4h6v6M20 4l-9 9"/><path d="M18 14v5a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V7a1 1 0 0 1 1-1h5"/>'
  };
  const icon = (name, cls = '') => `<svg class="i ${cls}" aria-hidden="true"><use href="#i-${name}"/></svg>`;
  const sprite = `<svg xmlns="http://www.w3.org/2000/svg" hidden aria-hidden="true" width="0" height="0">${Object.entries(ICONS)
    .map(([k, v]) => `<symbol id="i-${k}" viewBox="0 0 24 24">${v}</symbol>`).join('')}</svg>`;
  document.body.insertAdjacentHTML('afterbegin', sprite);

  /* ---------- 主题 ---------- */
  const root = document.documentElement;
  const setTheme = (t) => {
    root.setAttribute('data-theme', t);
    try { localStorage.setItem('cairn-theme', t); } catch (_) { /* 隐私模式下忽略 */ }
    const meta = $('meta[name="theme-color"]');
    if (meta) meta.setAttribute('content', t === 'dark' ? '#121110' : '#faf9f7');
    $$('[data-theme-toggle]').forEach((b) => b.setAttribute('aria-label', t === 'dark' ? '切换到亮色主题' : '切换到暗色主题'));
  };
  setTheme(root.getAttribute('data-theme') || 'light');
  document.addEventListener('click', (e) => {
    if (e.target.closest('[data-theme-toggle]')) setTheme(root.getAttribute('data-theme') === 'dark' ? 'light' : 'dark');
  });

  /* ---------- 导航 ---------- */
  const nav = $('.nav');
  if (nav) {
    const onScroll = () => nav.classList.toggle('is-scrolled', window.scrollY > 8);
    onScroll();
    window.addEventListener('scroll', onScroll, { passive: true });
  }
  const menu = $('#nav-menu');
  const menuBtn = $('[data-nav-toggle]');
  if (menu && menuBtn) {
    const setMenu = (open) => {
      menu.classList.toggle('is-open', open);
      menuBtn.setAttribute('aria-expanded', String(open));
      menuBtn.innerHTML = icon(open ? 'x' : 'menu');
    };
    menuBtn.innerHTML = icon('menu');
    menuBtn.addEventListener('click', () => setMenu(!menu.classList.contains('is-open')));
    menu.addEventListener('click', (e) => { if (e.target.closest('a, button')) setMenu(false); });
    document.addEventListener('keydown', (e) => { if (e.key === 'Escape') setMenu(false); });
    window.matchMedia('(min-width: 48.01em)').addEventListener('change', () => setMenu(false));
  }
  $$('[data-year]').forEach((el) => { el.textContent = new Date().getFullYear(); });

  /* ---------- 滚动显现 ---------- */
  const reveals = $$('.reveal');
  if (reduceMotion || !('IntersectionObserver' in window)) {
    reveals.forEach((el) => el.classList.add('is-visible'));
  } else {
    const io = new IntersectionObserver((entries) => {
      entries.forEach((en) => { if (en.isIntersecting) { en.target.classList.add('is-visible'); io.unobserve(en.target); } });
    }, { threshold: 0.12, rootMargin: '0px 0px -8% 0px' });
    reveals.forEach((el) => io.observe(el));
  }

  /* ---------- 数字滚动 ---------- */
  const countUp = (el) => {
    const end = parseFloat(el.dataset.count);
    const dec = parseInt(el.dataset.decimals || '0', 10);
    const fmt = (v) => (el.dataset.prefix || '') + v.toFixed(dec) + (el.dataset.suffix || '');
    if (reduceMotion) { el.textContent = fmt(end); return; }
    const dur = 1200; const t0 = performance.now();
    const tick = (now) => {
      const p = Math.min((now - t0) / dur, 1);
      el.textContent = fmt(end * (1 - Math.pow(1 - p, 3)));
      if (p < 1) requestAnimationFrame(tick);
    };
    requestAnimationFrame(tick);
  };
  const counters = $$('[data-count]');
  if (counters.length && 'IntersectionObserver' in window) {
    const cio = new IntersectionObserver((entries) => {
      entries.forEach((en) => { if (en.isIntersecting) { countUp(en.target); cio.unobserve(en.target); } });
    }, { threshold: 0.6 });
    counters.forEach((el) => { el.textContent = (el.dataset.prefix || '') + (0).toFixed(parseInt(el.dataset.decimals || '0', 10)) + (el.dataset.suffix || ''); cio.observe(el); });
  } else counters.forEach(countUp);

  /* ---------- Toast ---------- */
  let region;
  const TOAST_ICON = { info: 'info', success: 'check', warning: 'alert', error: 'alert' };
  function toast({ title, message = '', type = 'info', duration = 4200 } = {}) {
    if (!region) {
      region = document.createElement('div');
      region.className = 'toast-region';
      region.setAttribute('role', 'status');
      region.setAttribute('aria-live', 'polite');
      document.body.appendChild(region);
    }
    while (region.children.length >= 4) region.firstElementChild.remove();
    const el = document.createElement('div');
    el.className = `toast toast--${type}`;
    el.style.setProperty('--toast-dur', `${duration}ms`);
    el.innerHTML = `
      <span class="toast__icon">${icon(TOAST_ICON[type] || 'info')}</span>
      <div><div class="toast__title"></div>${message ? '<div class="toast__msg"></div>' : ''}</div>
      <button class="toast__close" type="button" aria-label="关闭提示">${icon('x')}</button>
      <span class="toast__bar"></span>`;
    $('.toast__title', el).textContent = title || '';
    if (message) $('.toast__msg', el).textContent = message;
    region.appendChild(el);

    let remaining = duration; let started = Date.now(); let timer;
    const close = () => {
      clearTimeout(timer);
      if (el.classList.contains('is-leaving')) return;
      el.classList.add('is-leaving');
      setTimeout(() => el.remove(), reduceMotion ? 0 : 220);
    };
    const start = () => { started = Date.now(); timer = setTimeout(close, remaining); };
    const pause = () => { clearTimeout(timer); remaining -= Date.now() - started; };
    el.addEventListener('mouseenter', pause); el.addEventListener('mouseleave', start);
    el.addEventListener('focusin', pause); el.addEventListener('focusout', start);
    $('.toast__close', el).addEventListener('click', close);
    start();
    return { close };
  }

  /* ---------- 弹窗(基于 <dialog>,自带焦点管理与 Esc 关闭) ---------- */
  const modal = {
    open(id, trigger) {
      const dlg = document.getElementById(id);
      if (!dlg || dlg.open) return;
      dlg._trigger = trigger || document.activeElement;
      dlg.classList.remove('is-done');
      dlg.showModal();
      requestAnimationFrame(() => requestAnimationFrame(() => dlg.classList.add('is-open')));
      // showModal handles autofocus. A delayed second focus can steal the
      // first Tab press or move focus off a newly selected scroll region.
      if (!dlg.contains(document.activeElement) || document.activeElement === dlg) {
        const focusTarget = $('[autofocus]', dlg) || $('input, select, textarea, button:not([hidden]), [tabindex="0"]', dlg);
        focusTarget?.focus({ preventScroll: true });
      }
    },
    close(dlg) {
      if (!dlg || !dlg.open) return;
      dlg.classList.remove('is-open');
      setTimeout(() => { dlg.close(); if (dlg._trigger && dlg._trigger.focus) dlg._trigger.focus({ preventScroll: true }); }, reduceMotion ? 0 : 240);
    }
  };
  document.addEventListener('click', (e) => {
    const opener = e.target.closest('[data-modal-open]');
    if (opener) { e.preventDefault(); modal.open(opener.dataset.modalOpen, opener); return; }
    const closer = e.target.closest('[data-modal-close]');
    if (closer) { modal.close(closer.closest('dialog')); return; }
    if (e.target.matches && e.target.matches('dialog.modal')) modal.close(e.target); // 点击遮罩
  });
  $$('dialog.modal').forEach((dlg) => dlg.addEventListener('cancel', (e) => { e.preventDefault(); modal.close(dlg); }));

  /* ---------- 复制 ---------- */
  async function copy(text, label = '已复制到剪贴板') {
    try {
      await navigator.clipboard.writeText(text);
    } catch (_) {
      const ta = document.createElement('textarea');
      ta.value = text; ta.style.position = 'fixed'; ta.style.opacity = '0';
      document.body.appendChild(ta); ta.select();
      try { document.execCommand('copy'); } catch (__) { toast({ title: '复制失败', message: '请手动选择并复制', type: 'error' }); ta.remove(); return false; }
      ta.remove();
    }
    toast({ title: label, type: 'success', duration: 2200 });
    return true;
  }
  document.addEventListener('click', async (e) => {
    const btn = e.target.closest('[data-copy-target], [data-copy-text]');
    if (!btn) return;
    const text = btn.dataset.copyText || ($(btn.dataset.copyTarget) || {}).innerText || '';
    if (await copy(text.trim(), btn.dataset.copyLabel || '已复制到剪贴板') && btn.classList.contains('copy-btn')) {
      const old = btn.innerHTML;
      btn.classList.add('is-done'); btn.innerHTML = `${icon('check')} 已复制`;
      setTimeout(() => { btn.classList.remove('is-done'); btn.innerHTML = old; }, 1600);
    }
  });
  $$('.copy-btn:empty').forEach((b) => { b.innerHTML = `${icon('copy')} 复制`; });

  /* ---------- 标签页(含键盘左右切换) ---------- */
  $$('.tabs').forEach((tabs) => {
    const list = $('[role="tablist"]', tabs);
    const btns = $$('[role="tab"]', list);
    const select = (btn, focus) => {
      btns.forEach((b) => {
        const on = b === btn;
        b.setAttribute('aria-selected', String(on)); b.tabIndex = on ? 0 : -1;
        const panel = document.getElementById(b.getAttribute('aria-controls'));
        if (panel) panel.hidden = !on;
      });
      if (focus) btn.focus();
    };
    btns.forEach((b, i) => {
      b.addEventListener('click', () => select(b));
      b.addEventListener('keydown', (e) => {
        const map = { ArrowRight: 1, ArrowLeft: -1 };
        if (e.key in map) { e.preventDefault(); select(btns[(i + map[e.key] + btns.length) % btns.length], true); }
        if (e.key === 'Home') { e.preventDefault(); select(btns[0], true); }
        if (e.key === 'End') { e.preventDefault(); select(btns[btns.length - 1], true); }
      });
    });
    select(btns.find((b) => b.getAttribute('aria-selected') === 'true') || btns[0]);
  });

  /* ---------- 终端演示:按脚本逐行输出,进入视口才开始,可重播 ---------- */
  $$('[data-terminal]').forEach((term) => {
    const body = $('[data-term-body]', term);
    const script = JSON.parse(document.getElementById(term.dataset.script).textContent);
    let run = 0;
    const play = async () => {
      const id = ++run; body.innerHTML = '';
      for (const [i, step] of script.entries()) {
        if (id !== run) return;
        const ln = document.createElement('span');
        ln.className = 'ln'; ln.innerHTML = step.t || '&nbsp;';
        if (reduceMotion) ln.style.cssText = 'opacity:1;transform:none';
        body.appendChild(ln);
        body.scrollTop = body.scrollHeight;
        if (!reduceMotion) await sleep(step.d ?? 420 + (i % 3) * 80);
      }
      if (id === run) body.insertAdjacentHTML('beforeend', '<span class="ln" style="animation-delay:0s"><span class="t-prompt">❯</span> <span class="cursor"></span></span>');
    };
    const replay = $('[data-term-replay]', term);
    if (replay) replay.addEventListener('click', play);
    if ('IntersectionObserver' in window) {
      const tio = new IntersectionObserver((en) => { if (en[0].isIntersecting) { play(); tio.disconnect(); } }, { threshold: 0.35 });
      tio.observe(term);
    } else play();
  });

  /* ---------- 目录高亮(产品页) ---------- */
  const tocLinks = $$('.toc a[href^="#"]');
  if (tocLinks.length && 'IntersectionObserver' in window) {
    const map = new Map(tocLinks.map((a) => [a.getAttribute('href').slice(1), a]));
    const sio = new IntersectionObserver((entries) => {
      entries.forEach((en) => {
        if (!en.isIntersecting) return;
        tocLinks.forEach((a) => { a.classList.remove('is-active'); a.removeAttribute('aria-current'); });
        const a = map.get(en.target.id);
        if (a) { a.classList.add('is-active'); a.setAttribute('aria-current', 'true'); }
      });
    }, { rootMargin: '-25% 0px -65% 0px' });
    map.forEach((_, id) => { const s = document.getElementById(id); if (s) sio.observe(s); });
  }

  /* ---------- 云服务入口:没有配置控制台地址时不显示 ---------- */
  const consoleUrl = (window.CAIRN_CONFIG?.consoleUrl || '').replace(/\/+$/, '');
  $$('[data-console]').forEach((link) => {
    link.hidden = !consoleUrl;
    if (consoleUrl) link.href = `${consoleUrl}/console/`;
  });
  $$('[data-console-off]').forEach((el) => { el.hidden = !!consoleUrl; });

  /* ---------- 候补名单表单 ---------- */
  const form = $('#waitlist-form');
  if (form) {
    const endpoint = window.CAIRN_CONFIG?.waitlistEndpoint;
    if (endpoint) {
      $$('[data-start]').forEach(link => {
        link.dataset.modalOpen = 'waitlist-modal';
        link.textContent = '加入早期体验';
      });
    }
    const emailField = $('#wl-email').closest('.field');
    const err = $('.field__error', emailField);
    const validEmail = (v) => /^[^\s@]+@[^\s@]+\.[^\s@]{2,}$/.test(v);
    $('#wl-email').addEventListener('input', () => { emailField.classList.remove('has-error'); err.textContent = ''; });
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      if (!endpoint) return;
      const email = $('#wl-email').value.trim();
      if (!validEmail(email)) {
        emailField.classList.add('has-error'); err.textContent = '请输入有效的邮箱地址,例如 name@company.com';
        $('#wl-email').focus(); toast({ title: '邮箱格式不正确', message: '检查后再提交一次', type: 'error' }); return;
      }
      const submit = $('[type="submit"]', form);
      if (submit.disabled) return;
      submit.disabled = true;
      submit.setAttribute('aria-busy', 'true'); submit.textContent = '提交中…';
      try {
        const res = await fetch(endpoint, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ email, scenario: $('#wl-scenario').value, note: $('#wl-note').value }) });
        if (!res.ok) throw new Error(res.status);
      } catch (_) {
        toast({ title: '提交失败', message: '网络或服务异常,请稍后重试', type: 'error' });
        return;
      } finally {
        submit.disabled = false; submit.removeAttribute('aria-busy'); submit.textContent = '加入候补名单';
      }
      $('#wl-done-title').textContent = '已加入候补名单';
      $('#wl-done-text').textContent = '有进展时我们会发邮件通知你。';
      $('#waitlist-modal').classList.add('is-done');
      toast({ title: '已加入候补名单', type: 'success' });
      form.reset();
    });
  }

  /* ---------- 设计规范页的演示触发器 ---------- */
  document.addEventListener('click', (e) => {
    const t = e.target.closest('[data-toast-demo]');
    if (t) {
      const type = t.dataset.toastDemo;
      const text = { info: ['这是一条提示', '用于中性的状态信息'], success: ['保存成功', '更改已生效'], warning: ['磁盘使用率偏高', 'WAL 积压持续增长,请检查上传'], error: ['上传失败', 'S3 连接超时,将自动重试'] }[type];
      toast({ title: text[0], message: text[1], type });
    }
    const m = e.target.closest('[data-motion-demo]');
    if (m) { const box = $('.motion-demo'); box.classList.remove('is-run'); void box.offsetWidth; box.classList.add('is-run'); }
  });

  // An off-screen drawer must be inert. Restore only elements that were
  // interactive before it opened, including the trigger when still present.
  function openDrawer(drawer, trigger, fallback) {
    const background = [...document.body.children].filter(el =>
      el !== drawer && el instanceof HTMLElement && !el.inert && !el.matches('script, style, dialog'));
    background.forEach(el => { el.inert = true; });
    drawer.inert = false;
    drawer.classList.add('is-open');
    drawer.setAttribute('aria-hidden', 'false');
    const focusClose = () => {
      if (!drawer.inert && !drawer.contains(document.activeElement)) {
        $('button[data-drawer-close]', drawer).focus({ preventScroll: true });
      }
    };
    focusClose();
    if (!drawer.contains(document.activeElement)) requestAnimationFrame(() => requestAnimationFrame(focusClose));
    return () => {
      background.forEach(el => { el.inert = false; });
      drawer.inert = true;
      drawer.classList.remove('is-open');
      drawer.setAttribute('aria-hidden', 'true');
      (trigger?.isConnected ? trigger : fallback)?.focus({ preventScroll: true });
    };
  }

  window.Cairn = { toast, modal, openDrawer, copy, icon };
})();
