const assert = require('node:assert/strict');
const http = require('node:http');
const test = require('node:test');
const {Client} = require('../../sdk/node');

// Answers 503 while down.
async function collector(t) {
  const state = {down:true, logs:new Map(), hang:false};
  const server = http.createServer((request, response) => {
    let body = '';
    request.on('data', part => { body += part; }).on('end', () => {
      if (state.hang) return;
      if (state.down) { response.writeHead(503).end(); return; }
      const logs = body.trim().split('\n').map(line => JSON.parse(line));
      for (const log of logs) state.logs.set(log.log_id, log);
      response.end(JSON.stringify({accepted:logs.length, duplicates:0, rejected:0}));
    });
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  t.after(() => { server.closeAllConnections(); server.close(); });
  state.url = 'http://127.0.0.1:' + server.address().port;
  return state;
}

test('an outage longer than the first retries loses nothing', async t => {
  const state = await collector(t);
  const errors = [];
  const client = new Client('api', {url:state.url, token:'t', interval:10, onError:e => errors.push(e)});
  for (let i = 0; i < 450; i++) client.log('m' + i);
  await assert.rejects(client.flush(), /503/);
  state.down = false;
  await client.flush();
  assert.equal(state.logs.size, 450);
  assert.deepEqual(errors, []);
  await client.close();
});

test('closing gives up on a server that stays away and says how much was lost', async t => {
  const state = await collector(t);
  const client = new Client('api', {url:state.url, token:'t'});
  client.log('one');
  client.log('two');
  await assert.rejects(client.close(), /2 logs were not sent/);
});

test('logging never throws into the application', async t => {
  const state = await collector(t);
  const errors = [];
  const client = new Client('api', {url:state.url, token:'t', capacity:5, onError:e => errors.push(e.message)});
  const circular = {amount:5n};
  circular.self = circular;
  assert.ok(client.log('odd', {timestamp:'not a time', attributes:circular}));
  for (let i = 0; i < 9; i++) client.log('m' + i);
  assert.equal(errors.length, 5);
  assert.equal(errors[0], 'Cairn queue full');
  state.down = false;
  await assert.rejects(client.flush(), /queue full/);
  const odd = [...state.logs.values()].find(log => log.message === 'odd');
  assert.deepEqual(odd.attributes, {amount:'5', self:'[Circular]'});
  await client.close();
});

test('the Pino stream outlives a full queue, a huge line and other text', async t => {
  const state = await collector(t);
  const errors = [];
  const client = new Client('api', {url:state.url, token:'t', capacity:4, onError:e => errors.push(e.message)});
  const stream = client.pino();
  stream.on('error', error => assert.fail(error));
  stream.write(JSON.stringify({level:50, time:Date.now(), msg:'x'.repeat(500 * 1024)}) + '\n');
  stream.write('plain text\n');
  stream.write('y'.repeat(9 << 20));
  stream.write('the rest\n');
  for (let i = 0; i < 6; i++) stream.write(JSON.stringify({level:30, msg:'m' + i}) + '\n');
  state.down = false;
  await new Promise(resolve => stream.end(resolve));
  const messages = [...state.logs.values()].map(log => log.message.slice(0, 10));
  assert.deepEqual(messages, ['xxxxxxxxxx', 'plain text', 'm0', 'm1']);
  assert.deepEqual(errors.slice(0, 3), ['Event exceeds 480 KiB', 'Pino line too long', 'Cairn queue full']);
  await assert.rejects(client.close(), /480 KiB/);
});

test('retrying alone does not keep a process running', async t => {
  const state = await collector(t);
  const code = `const {Client}=require(${JSON.stringify(require.resolve('../../sdk/node'))});
    const c=new Client('api',{url:${JSON.stringify(state.url)},token:'t',interval:1});c.log('m');setTimeout(()=>{},300)`;
  const started = Date.now();
  await require('node:util').promisify(require('node:child_process').execFile)(process.execPath, ['-e', code]);
  assert.ok(Date.now() - started < 5000);
});
