// Integration test with a private pair of sibling containers. Only the Grafana
// plugin receives a read key. Both host ports are random loopback bindings.
const { chromium } = require('playwright-core');
const { execFileSync } = require('node:child_process');
const { randomBytes } = require('node:crypto');
const assert = require('node:assert/strict');
const path = require('node:path');

const secret = () => randomBytes(24).toString('hex');
const user = 'admin', password = secret(), read = secret(), write = secret();
const id = 'cairn-logs-datasource';
const image = 'grafana/grafana:13.2.4';
const env = { ...process.env, CAIRN_ADMIN_PASSWORD: secret(), CAIRN_WRITE_TOKEN: write,
  CAIRN_READ_TOKEN: read, GF_SECURITY_ADMIN_PASSWORD: password };
const run = (...args) => execFileSync('docker', args, { env, timeout: 90000, encoding: 'utf8' }).trim();
const show = str => str.replaceAll(read, '[read]').replaceAll(write, '[write]').replaceAll(password, '[admin]');

async function main() {
  const base = run('run', '-d', '-p', '127.0.0.1::4318', '-p', '127.0.0.1::3000', '-e', 'CAIRN_ADMIN_PASSWORD',
    '-e', 'CAIRN_READ_TOKEN', '-e', 'CAIRN_WRITE_TOKEN', process.env.CAIRN_TEST_IMAGE || 'cairn:verification', '-allow-http');
  let grafana, browser, page;
  try {
    const cairn = 'http://' + run('port', base, '4318/tcp');
    const host = 'http://' + run('port', base, '3000/tcp');
    const plugin = path.resolve(__dirname, '../../deploy/grafana', id);
    grafana = run('run', '-d', '--network=container:' + base, '-v', `${plugin}:/var/lib/grafana/plugins/${id}:ro`,
      '-e', 'GF_ANALYTICS_REPORTING_ENABLED=false', '-e', 'GF_ANALYTICS_CHECK_FOR_UPDATES=false',
      '-e', 'GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES=false', '-e', 'GF_PLUGINS_PREINSTALL_DISABLED=true',
      '-e', 'GF_PLUGINS_PLUGIN_ADMIN_ENABLED=false', '-e', 'GF_NEWS_NEWS_FEED_ENABLED=false',
      '-e', 'GF_SECURITY_ADMIN_PASSWORD', '-e', 'GF_PLUGINS_ALLOW_LOADING_UNSIGNED_PLUGINS=' + id, image);
    for (let n = 0; n < 180; n++) {
      if (await fetch(host + '/api/health').then(r => r.ok).catch(() => false)) break;
      await new Promise(done => setTimeout(done, 250));
    }
    const ingest = await fetch(cairn + '/ingest/ndjson', { method: 'POST',
      headers: { 'Content-Type': 'application/x-ndjson', Authorization: 'Bearer ' + write },
      body: JSON.stringify({ level: 'ERROR', service: 'payments', message: 'Cairn Grafana smoke event', trace_id: 'test-grafana' }) });
    assert.equal((await ingest.json()).accepted, 1);
    const executablePath = process.env.UI_EXECUTABLE || (process.platform === 'darwin' ? '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome' : undefined);
    browser = await chromium.launch({ executablePath, headless: true });
    const context = await browser.newContext({ baseURL: host, locale: 'en-US' });
    await context.route('**/*', route => {
      const url = route.request().url();
      return url.startsWith(host + '/') || url.startsWith('data:') || url.startsWith('blob:') ? route.continue() : route.abort();
    });
    const request = context.request;
    const login = await request.post('/login', { data: { user, password } });
    assert(login.ok(), 'Grafana login failed');
    const record = { type: id, name: 'Cairn Test', uid: 'cairn-sample', access: 'proxy', isDefault: true,
      url: 'http://127.0.0.1:4318', jsonData: { endpoint: 'http://127.0.0.1:4318' }, secureJsonData: { token: read } };
    const ds = await request.post('/api/datasources', { data: record });
    assert(ds.ok(), show(await ds.text()));
    const current = await (await request.get('/api/datasources/uid/' + record.uid)).json();
    assert(!JSON.stringify(current).includes(read), 'Browser received the unmasked key');
    assert(current.secureJsonFields.token);
    const sql = 'SELECT timestamp, message, level, service FROM logs ORDER BY timestamp DESC LIMIT 10';
    const post = await request.post('/api/datasources/proxy/uid/' + record.uid + '/query', {
      data: { sql, time_range: { from: new Date(Date.now()-3600000).toISOString(), to: new Date().toISOString() } },
    });
    assert(post.ok(), 'Proxy: ' + post.status() + ' ' + show(await post.text()));
    assert.equal((await post.json()).rows[0][1], 'Cairn Grafana smoke event');
    page = await context.newPage();
    page.setDefaultTimeout(16000);
    const seen = [];
    page.on('pageerror', err => console.warn(show(err.message)));
    page.on('response', resp => { if (resp.url().endsWith('/query')) seen.push(resp.status()); });
    const panel = { main: { datasource: record.uid, queries: [{ refId: 'A', sql,
      datasource: { type: id, uid: record.uid } }], range: { from: 'now-1h', to: 'now' } } };
    await page.goto('/explore?schemaVersion=1&panes=' + encodeURIComponent(JSON.stringify(panel)) + '&orgId=1');
    const editor = page.getByLabel('Cairn SQL', { exact: true });
    await editor.waitFor({ state: 'visible' });
    await page.getByText('Cairn Grafana smoke event', { exact: false }).first().waitFor({ state: 'visible' });
    await editor.fill("SELECT service, count(*) AS total FROM logs GROUP BY service");
    const query = page.waitForResponse(r => r.url().endsWith('/query') && r.request().postData()?.includes('count(*)'));
    await page.getByRole('button', { name: 'Run Cairn query' }).click();
    assert.equal((await query).status(), 200);
    assert(seen.length >= 2 && seen.every(status => status === 200));
    assert(!(await page.content()).includes(read));
    await page.goto('/connections/datasources/edit/' + record.uid);
    await page.getByRole('button', { name: 'Replace saved key' }).waitFor({ state: 'visible' });
    const endpoint = page.getByLabel('Cairn server', { exact: true }).first();
    await endpoint.fill('');
    await endpoint.pressSequentially('http://127.0.0.1:4318/');
    await endpoint.press('Tab');
    assert.equal(await endpoint.inputValue(), record.url);
    await page.getByRole('button', { name: /Save & test/i }).click();
    await page.getByText('Cairn accepted the read key.', { exact: false }).first().waitFor({ state: 'visible' });
    console.log('PASS Grafana plug-in loaded, encrypted read key, real proxy query, Explore log frame and aggregation');
  } catch (error) {
    if (page) console.warn(show((await page.locator('body').innerText()).slice(-1000)));
    if (grafana) console.warn(show(run('logs', '--tail', '70', grafana).split('\n').filter(l => l.includes('level=error') || l.includes(id)).join('\n').slice(-1600)));
    throw error;
  } finally {
    if (browser) await browser.close();
    if (grafana) run('rm', '-f', grafana);
    run('rm', '-f', base);
  }
}
main().catch(e => { console.error(show(e.stack)); process.exitCode = 1; });
