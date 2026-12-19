const pino = require('pino');
const winston = require('winston');
const {once} = require('node:events');
const {Client} = require('../../sdk/node');

// Only produce intentional failures for the isolated SDK integration test.
function logIncidents(p, w, ids) {
  const cases = [
    ['pino', () => new Date('2026-14-01T12:00:00Z').toISOString()],
    ['winston', () => decodeURIComponent('%C3%28')],
    ['winston-message', () => new URL('missing scheme')],
    ['winston-description', () => require('node:zlib').inflateSync(Buffer.from('downstream returned HTML'))],
  ];
  for (const [name, operation] of cases) {
    try {
      operation();
    } catch (err) {
      const trace_id = ids[name];
      if (!trace_id) throw new Error('Expected a separate trace ID for each test');
      if (name === 'pino') p.error({trace_id, err}, 'Could not schedule delivery');
      if (name === 'winston') w.error('Could not decode callback', {trace_id, err, batch: 'a'.repeat(5400)});
      if (name === 'winston-message') w.error(Object.assign(err, {trace_id}));
      if (name === 'winston-description') w.error('Could not unpack shipment', Object.assign(err, {trace_id}));
      // Only the independent test harness receives the expected message.
      console.log(JSON.stringify({name, trace_id, message: err.message, type: err.name}));
      continue;
    }
    throw new Error('Invalid input was unexpectedly accepted');
  }
}

function checkWinston(w) {
  const trace_id = 'sdk-winston';
  const direct = Object.assign(new Error('actual failure'), {trace_id,
    'exception.message':'custom detail', 'exception.type':'Reported'});
  w.error(direct);
  const error = Object.assign(new TypeError('missing operator@example.invalid'), {code:'BAD_INPUT'});
  w.error('invalid request', {trace_id, error});
  w.error({trace_id, message:new Error('unable to export')});
  w.error('manifest rejected', Object.assign(new SyntaxError('bad checksum'), {trace_id, code:'INVALID_SUM'}));
  // A formatter may have deliberately removed the Error from the visible message.
  w.error({trace_id, message:'content removed', [Symbol.for('splat')]:[new Error('hidden detail')]});
  const err = new Error('could not persist');
  err.stack = 'frame\n'.repeat(90000);
  w.error('large stack', {trace_id, err});
  w.error('large input', {trace_id, err:new Error('x'.repeat(250 * 1024)), hint:'p'.repeat(240 * 1024)});
  // The transport must not add fields to (or mutate) a shared Error.
  if (Object.hasOwn(err, 'type') || Object.hasOwn(error, 'type')) throw new Error('Error mutated');
}

async function main() {
  const client = new Client('sdk-node');
  client.log('node direct', {trace_id:'sdk-check', attributes:{test:true}});
  const destination = client.pino();
  const p = pino({base:null}, destination);
  p.info({trace_id:'sdk-check', test:true}, 'node pino');
  const w = winston.createLogger({transports:[client.winston()]});
  w.warn('node winston', {trace_id:'sdk-check', test:true});
  if (process.argv[2] === '--test-incidents') logIncidents(p, w, JSON.parse(process.argv[3]));
  if (process.argv[2] === '--test-exceptions') checkWinston(w);
  const finished = once(w, 'finish');
  w.end();
  await finished;
  const pinoFinished = once(destination, 'finish');
  destination.end();
  await pinoFinished;
  await client.close();
}
main().catch(err=>{console.error(err);process.exitCode=1;});
