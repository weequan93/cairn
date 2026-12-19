// The design prototype must work from site/ alone. Serve files from memory
// through Playwright so any attempt to call a real API or a remote asset fails.
const assert = require('node:assert/strict');
const path = require('node:path');
const {chromium, firefox, webkit} = require('playwright-core');
const root = path.resolve(__dirname, '../../site');
const origin = 'https://cairn-prototype.invalid';
const engine = process.env.UI_BROWSER || 'chromium';
const executablePath = process.env.UI_EXECUTABLE || (engine === 'chromium' && process.platform === 'darwin'
  ? '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome' : undefined);
const pages = {
  index: '#ov-root .metric', sources: '#src-root table', logs: '#lg-list button.log-row',
  keys: '#keys-root table', parsers: '#pr-list table', storage: '#st-mode', compliance: '#del-list table',
};

async function suite() {
  const browser = await ({chromium, firefox, webkit})[engine].launch({executablePath});
  const issues = [];
  try {
    const context = await browser.newContext({baseURL: origin, colorScheme: 'light', reducedMotion: 'reduce',
      serviceWorkers: 'block', viewport: {width: 1280, height: 900}});
    await context.route('**/*', async route => {
      const req = route.request(), url = new URL(req.url());
      const file = path.resolve(root, '.' + decodeURIComponent(url.pathname));
      if (url.origin !== origin || !file.startsWith(root + path.sep) || req.method() !== 'GET'
          || ['xhr', 'fetch', 'eventsource', 'websocket'].includes(req.resourceType())) {
        issues.push('Unexpected request ' + req.method() + ' ' + req.url());
        return route.abort();
      }
      try {
        await route.fulfill({path: file});
      } catch (error) {
        issues.push(file + ' ' + error.message);
        await route.abort();
      }
    });
    // No actual clipboard or background connections, even if UI code changes.
    await context.routeWebSocket(/.*/, socket => { issues.push('WebSocket ' + socket.url()); socket.close(); });
    await context.addInitScript(() => {
      Object.defineProperty(navigator, 'clipboard', {value: {writeText: async text => { window.testCopy = text; }}});
    });
    const page = await context.newPage();
    page.setDefaultTimeout(6000);
    page.on('pageerror', error => issues.push(String(error)));
    page.on('console', msg => { if (msg.type() === 'error') issues.push(msg.text()); });
    const el = s => page.locator(s);
    const click = s => el(s).click();
    const fill = (s, val) => el(s).fill(val);
    const visible = (s, timeout) => el(s).first().waitFor({state:'visible', timeout});
    const focused = s => page.waitForFunction(sel => document.activeElement.matches(sel), s).catch(async error => {
      const active = await page.evaluate(() => document.activeElement.tagName + '#' + document.activeElement.id);
      throw Error(`Expected focus on ${s}, got ${active}. ${issues.join(', ')}`, {cause: error});
    });
    const openLog = async (list, drawer) => {
      const close = drawer + ' button[data-drawer-close]';
      // Check focus while the activation event still bubbles. A transition
      // on inherited visibility can leave both the trigger and dialog inert
      // to the next keystroke, even when focus eventually moves.
      await page.evaluate(selector => {
        window.focusOnOpen = false;
        document.addEventListener('click', () => {
          window.focusOnOpen = document.activeElement.matches(selector);
        }, {once: true});
      }, close);
      await el(list + ' button.log-row').first().press('Enter');
      assert.ok(await page.evaluate(() => window.focusOnOpen), 'Immediate keyboard focus in ' + drawer);
      await focused(close);
    };
    const go = async name => {
      await page.goto('/app/' + name + '.html');
      await visible(pages[name]);
      await page.evaluate(async () => {
        const faces = await Promise.all([document.fonts.load('16px Inter'),document.fonts.load('14px "JetBrains Mono"')]);
        if (faces.some(fonts => !fonts.length || fonts[0].status !== 'loaded')) throw Error('Missing local font');
        await document.fonts.ready;
      });
      assert.deepEqual(issues, []);
    };
    const stored = () => page.evaluate(() => JSON.parse(localStorage.getItem('cairn-demo-state')));
    let audits = 0;
    const audit = async name => {
      if (engine !== 'chromium') return;
      if (!await page.evaluate(() => !!window.axe)) await page.evaluate(require('axe-core').source);
      const problems = await page.evaluate(async () => {
        await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        const result = await window.axe.run(document, {
          runOnly: {type: 'tag', values: ['wcag2a','wcag2aa','wcag21a','wcag21aa','wcag22aa']},
          resultTypes: ['violations']
        });
        return result.violations.map(v => [v.id, v.nodes[0].target, v.nodes[0].failureSummary]);
      });
      assert.deepEqual(problems, [], name + ' ' + JSON.stringify(problems));
      audits++;
    };
    const fits = async name => {
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
      assert.ok(overflow < 2, `${name} at ${page.viewportSize().width}px overflows by ${overflow}px`);
    };

    for (const file of ['design-system.html', 'product.html', 'docs/index.html', 'index.html']) {
      await page.goto('/' + file);
      await visible('main h1');
      await page.evaluate(() => document.fonts.ready);
      for (const width of [375, 820, 1280]) {
        await page.setViewportSize({width, height: 850});
        await fits(file);
      }
      if (file === 'product.html') {
        await fill('#explorer-search', 'timeout');
        await visible('#explorer-rows mark');
        await openLog('#explorer-rows', '#log-drawer');
        assert.match(await el('#drawer-sql').textContent(), /ORDER BY timestamp/);
        await page.keyboard.press('Escape');
        await focused('#explorer-rows button.log-row');
      }
    }
    for (const tab of ['curl', 'vec', 'dock', 'k8s', 'otel', 'loki']) {
      await click('#t-' + tab);
      await visible('#c-' + tab);
      await click('#p-' + tab + ' .copy-btn');
      assert.equal(await page.evaluate(() => window.testCopy), (await el('#c-' + tab).innerText()).trim());
    }
    await click('.nav__actions [data-start]');
    await page.waitForURL('**/docs/09-operations.html');
    await visible('main h1');
    await page.evaluate(() => document.fonts.ready);
    assert.deepEqual(issues, []);
    console.log('PASS offline site, product explorer, setup links and six collector examples');

    const ready = {};
    for (const name of Object.keys(pages)) {
      await go(name);
      ready[name] = await page.evaluate(() => Math.round(performance.now()));
      await visible('.demo-bar[role="note"]');
      assert.match(await el('.demo-bar').innerText(), /演示数据/);
      assert.equal(await el('main h1').count(), 1);
      assert.equal(await el('.side-link[aria-current=page]').getAttribute('href'), name + '.html');
      assert.deepEqual(await el('.side-link').evaluateAll(links => links.map(a => a.getAttribute('href'))),
        Object.keys(pages).map(key => key + '.html'));
      for (const width of [375, 820, 1280]) {
        await page.setViewportSize({width, height: 850});
        await fits(name);
        if (width < 1024) {
          await visible('[data-side-open]');
          await el('[data-side-open]').press('Enter');
          await visible('.is-side-open');
          await focused('#app-side button[data-side-close]');
          await page.keyboard.press('Escape');
          await focused('[data-side-open]');
        }
      }
      assert.equal(await el('th:not([scope])').count(), 0, name);
      await audit(name + ' light');
      await click('[data-theme-toggle]');
      assert.equal(await el('html').getAttribute('data-theme'), 'dark');
      await fits(name);
      await audit(name + ' dark');
      await click('[data-theme-toggle]');
    }
    console.log('PASS seven offline prototype pages, local fonts, themes, keyboard navigation and three widths');
    console.log('Local demo navigation through first content and fonts (ms)', JSON.stringify(ready));
    if (process.env.CAIRN_TEST_TIMING) assert.ok(Math.max(...Object.values(ready)) < 2000);
    if (audits) console.log('Prototype accessibility scans', audits);

    await go('logs');
    const measure = async (selector, type, action) => {
      // Measure from the actual input event to refreshed, laid-out rows in
      // the page. Browser automation transport time is outside this sample.
      await page.evaluate(([selector, type]) => {
        const list = document.querySelector('#lg-list');
        window.resultsReady = new Promise(resolve => {
          document.querySelector(selector).addEventListener(type, () => {
            const start = performance.now();
            const observer = new MutationObserver(() => {
              observer.disconnect();
              list.getBoundingClientRect();
              resolve(performance.now() - start);
            });
            observer.observe(list, {childList: true});
            setTimeout(() => { observer.disconnect(); resolve(-1); }, 2000);
          }, {once: true, capture: true});
        });
      }, [selector, type]);
      await action();
      const ms = await page.evaluate(() => window.resultsReady);
      assert.ok(ms >= 0, 'no updated log rows for ' + selector);
      console.log('Local demo ' + type + ' to refreshed results (ms)', ms.toFixed(1));
      if (process.env.CAIRN_TEST_TIMING) assert.ok(ms < 100, type + ' took ' + ms + 'ms');
    };
    await el('#lg-hist button').first().press('ArrowRight');
    await focused('#lg-hist button[data-i="1"]');
    await page.keyboard.press('Enter');
    await focused('#lg-clear-sel');
    await page.keyboard.press('Enter');
    await focused('#lg-hist button[data-i="0"]');
    const payments = '#lg-services [data-svc=payments]';
    await measure(payments, 'click', () => click(payments));
    assert.equal(await el(payments).getAttribute('aria-pressed'), 'true');
    await page.keyboard.press('/');
    await focused('#lg-q');
    await measure('#lg-q', 'input', () => fill('#lg-q', 'timeout'));
    await visible('#lg-list .log-row mark');
    await openLog('#lg-list', '#lg-drawer');
    await page.keyboard.press('Escape');
    await focused('#lg-list button.log-row');
    console.log('PASS log search and keyboard focus restoration');


    await go('sources');
    await click('#btn-add-source');
    await click('[data-sc=http]');
    await click('#wz-next');
    await fill('#wz-name', 'Console demo');
    await fill('#wz-service', 'demo-test');
    await click('#wz-next');
    await visible('#wz-code');
    const command = await el('#wz-code').innerText();
    assert.match(command, /cairn_demo_w_[a-f0-9]{40}/);
    assert.doesNotMatch(JSON.stringify(await stored()), /cairn_demo_w_[a-f0-9]{40}/);
    await click('[data-copy-target="#wz-code"]');
    await visible('.toast:has-text("已复制")');
    assert.equal(await page.evaluate(() => window.testCopy), command.trim());
    await el('#wz-sim-timeout').check();
    await click('#wz-next');
    await visible('#wz-wait.is-bad #wz-retry', 15000);
    await click('#wz-retry');
    await visible('#wz-wait.is-ok', 11000);
    await click('#wz-next');
    await focused('#btn-add-source');
    await visible('#src-root tr:has-text("Console demo")');
    assert.equal(await el('#wz-code').textContent(), '');
    await click('#src-root tr:has-text("Console demo") a');
    await visible('#lg-services [data-svc="demo-test"][aria-pressed=true]');
    await visible('#lg-list .log-row:has-text("hello cairn")');
    assert.equal(await el('#lg-list button.log-row').count(), 1);
    await go('sources');
    await click('#src-root tr:has-text("Console demo") [data-del]');
    await click('dialog[open] [data-dlg-ok]');
    await el('#src-root tr:has-text("Console demo")').waitFor({state: 'detached'});
    assert.equal((await stored()).keys.find(k => k.name === 'Console demo 写入').status, 'revoked');
    await page.goto('/app/logs.html?service=demo-test');
    await visible('#lg-list .log-row:has-text("hello cairn")');
    console.log('PASS source wizard, copy, timeout, retry, first event and cleanup');

    await go('keys');
    const revealOnce = async () => {
      await visible('dialog[open] .secret-box span');
      const token = await el('.secret-box span').innerText();
      assert.match(token, /^cairn_demo_r_[a-f0-9]{40}$/);
      assert.ok(!JSON.stringify(await stored()).includes(token));
      await page.keyboard.press('Escape');
      await visible('.secret-box');
      await el('[data-dlg-saved]').check();
      await click('[data-dlg-done]');
      await el('.secret-box').waitFor({state: 'detached'});
      assert.ok(!(await page.content()).includes(token));
      const row = el('#keys-root tr').filter({hasText: token.slice(0,18) + '…' + token.slice(-4)});
      await row.waitFor({state: 'visible'});
      return row;
    };
    await click('#btn-new-key');
    await fill('#km-name', 'offline test');
    await click('#key-form [type="submit"]');
    const old = await revealOnce();
    await old.locator('[data-rotate]').click();
    await click('dialog[open] [data-dlg-ok]');
    const fresh = await revealOnce();
    assert.match(await old.innerText(), /宽限期/);
    await fresh.locator('[data-revoke]').click();
    await click('dialog[open] .btn[data-dlg-cancel]');
    assert.match(await fresh.innerText(), /有效/);
    await fresh.locator('[data-revoke]').click();
    await click('dialog[open] [data-dlg-ok]');
    await fresh.locator('.status--bad').waitFor();
    console.log('PASS one-time key display, rotation, cancellation and confirmed revocation');

    await go('parsers');
    await click('[data-kind=json]');
    await fill('#pr-sample', '{"message":"<b>literal</b>"}\nnot JSON');
    await visible('#pr-preview .is-fail');
    await el('#pr-preview').getByText('<b>literal</b>', {exact: true}).waitFor();
    assert.equal(await el('#pr-preview b').count(), 0);
    await click('[data-kind=regex]');
    await click('#pr-backtest');
    await fill('#pr-regex', '^never-match$');
    await visible('#pr-backtest:enabled');
    assert.equal(await el('#pr-enable').isDisabled(), true);
    await click('#pr-backtest');
    await visible('#pr-backtest:enabled');
    assert.equal(await el('#pr-enable').isDisabled(), true);
    await fill('#pr-regex', '^(?<message>.+)$');
    await fill('#pr-name', 'offline rule');
    await click('#pr-backtest');
    await visible('#pr-enable:enabled');
    await click('#pr-enable');
    await visible('#pr-list tr:has-text("offline rule")');
    console.log('PASS escaped parser preview, invalidation of a pending test and activation');

    await go('storage');
    for (const [mode, code] of [['denied','ACCESS_DENIED'],['nobucket','NO_SUCH_BUCKET'],['network','NETWORK'],['ok','连接正常']]) {
      await el('#st-mode').selectOption(mode);
      await click('#st-test');
      await visible('#st-test-result:has-text("' + code + '")');
    }
    await click('[data-edit=default]');
    await fill('#ret-days', '2.5');
    await visible('#ret-err:not(:empty)');
    await fill('#ret-days', '2');
    await visible('#ret-impact .callout--warn');
    await el('#ret-days').press('Enter');
    await visible('dialog[open] [data-dlg-ok].btn--danger');
    assert.equal((await stored()).retention.default_days, 30);
    await click('dialog[open] [data-dlg-ok].btn--danger');
    await visible('#st-root td:has-text("2 天")');
    assert.equal((await stored()).retention.default_days, 2);
    console.log('PASS simulated storage failures, validation and confirmed retention impact');

    await go('compliance');
    await fill('#del-value', 'stale-value');
    await click('#del-estimate');
    await fill('#del-value', 'demo-erase');
    await visible('#del-estimate:enabled');
    assert.equal(await el('#del-submit').count(), 0);
    await click('#del-estimate');
    await click('#del-submit');
    await click('dialog[open] [data-dlg-ok]');
    for (const state of ['已登记', '已对查询隐藏', '重写中', '已完成']) {
      await visible('#del-list tr:has-text("demo-erase") [aria-label="进度:' + state + '"]', 13000);
    }
    await click('#tab-aud');
    await visible('#aud-list tr:has-text("demo-erase")');
    for (const [doc, nodes, edges] of [['02-architecture-and-storage', 8, 8], ['06-review-and-roadmap', 7, 6]]) {
      await page.goto('/docs/' + doc + '.html');
      const diagram = el('.flow-scroll svg');
      await diagram.waitFor({state:'visible'});
      assert.equal(await diagram.locator('rect').count(), nodes);
      assert.equal(await diagram.locator('path').count(), edges);
      await page.evaluate(() => document.fonts.ready);
      for (const width of [1280, 375]) {
        await page.setViewportSize({width, height:812});
        assert.ok(await diagram.evaluate(svg => {
          const box = svg.viewBox.baseVal;
          return document.documentElement.scrollWidth <= innerWidth + 1 &&
            [...svg.querySelectorAll('text')].every(t => {
              const r = t.getBBox();
              return r.x >= 0 && r.y >= 0 && r.x+r.width <= box.width && r.y+r.height <= box.height;
            });
        }), doc + ' at ' + width);
      }
    }
    console.log('PASS offline architecture and roadmap diagrams');
    assert.deepEqual(issues, []);
    console.log('PASS deletion invalidation, confirmation, progress and audit record');
  } finally {
    await browser.close();
  }
}
suite().catch(error => {console.error(error); process.exitCode = 1;});
