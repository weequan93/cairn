import assert from 'node:assert/strict';
import {test} from 'node:test';
import {createLogger} from '../../sdk/browser/index.js';
import {forward,traceID} from '../../deploy/cloud/forward.mjs';

const target='https://collector.example.invalid';
const config={CAIRN_URL:target,CAIRN_WRITE_TOKEN:'server-test',CAIRN_SERVICE:'api'};
const events=new EventTarget();
globalThis.addEventListener=events.addEventListener.bind(events);
globalThis.removeEventListener=events.removeEventListener.bind(events);
function browser(){
  const writer=createLogger({endpoint:target,token:'cairn_b_test',service:'web'});
  assert.equal(writer.log('hello',{fields:{attempt:1}}),true);
  return writer.close();
}

for(const scenario of [
  {name:'browser OTLP',path:'/v1/logs',send:browser,success:{},partial:{partialSuccess:{rejectedLogRecords:'1'}}},
  {name:'cloud NDJSON',path:'/ingest/ndjson',send:()=>forward([{message:'hello'}],config),
    success:{accepted:0,duplicates:1,rejected:0},partial:{accepted:0,rejected:1,duplicates:0}}
]){
  test(scenario.name+' preserves IDs across an incomplete acknowledgement',async t=>{
    const sent=[];
    t.mock.method(globalThis,'fetch',async (path,opts)=>{
      sent.push({path,key:opts.headers['Idempotency-Key'],body:opts.body});
      return sent.length===1?new Response('{"partial'):Response.json(scenario.success);
    });
    await scenario.send();
    assert.equal(sent.length,2);
    assert.equal(sent[0].path,target+scenario.path);
    assert.ok(sent[0].key);
    assert.deepEqual(sent[1],sent[0]);
  });
  test(scenario.name+' does not retry a definitive rejection',async t=>{
    const mock=t.mock.method(globalThis,'fetch',async ()=>Response.json(scenario.partial));
    await assert.rejects(scenario.send(),/rejected|partial/);
    assert.equal(mock.mock.callCount(),1);
  });
}

test('cloud NDJSON sends the other batches when one log is refused',async t=>{
  const sizes=[];
  t.mock.method(globalThis,'fetch',async (_,opts)=>{
    const lines=opts.body.trim().split('\n');
    sizes.push(lines.length);
    const rejected=lines.filter(line=>line.includes('bad-one')).length;
    return Response.json({accepted:lines.length-rejected,duplicates:0,rejected});
  });
  const records=Array.from({length:1000},(_,i)=>({message:i===3?'bad-one':'line '+i}));
  await assert.rejects(forward(records,config),/partial ingestion \(1 of 250/);
  assert.deepEqual(sizes,[250,250,250,250]);
});
test('cloud NDJSON isolates a log that is too large',async t=>{
  let stored=0;
  t.mock.method(globalThis,'fetch',async (_,opts)=>{
    const lines=opts.body.trim().split('\n');
    if(lines.some(line=>line.includes('huge')))return new Response('{}',{status:413});
    stored+=lines.length;
    return Response.json({accepted:lines.length,duplicates:0,rejected:0});
  });
  await assert.rejects(forward(Array.from({length:300},(_,i)=>({message:i===3?'huge':'line '+i})),config),/HTTP 413/);
  assert.equal(stored,299);
});
test('cloud NDJSON stops when the key is refused',async t=>{
  const mock=t.mock.method(globalThis,'fetch',async ()=>new Response('{}',{status:401}));
  await assert.rejects(forward(Array.from({length:600},()=>({message:'x'})),config),/HTTP 401/);
  assert.equal(mock.mock.callCount(),1);
});
test('trace IDs the server would refuse are left out',()=>{
  assert.equal(traceID(' abc '),'abc');
  assert.equal(traceID(12),'12');
  for(const bad of [undefined,null,{},'','a\nb','.','x'.repeat(257)])assert.equal(traceID(bad),undefined);
});
test('browser OTLP keeps logs while offline and sends them once online',async t=>{
  let online=false,stored=0,calls=0;
  const errors=[];
  t.mock.method(globalThis,'fetch',async (_,opts)=>{
    calls++;
    if(!online)throw new TypeError('Failed to fetch');
    stored+=JSON.parse(opts.body).resourceLogs[0].scopeLogs[0].logRecords.length;
    return Response.json({});
  });
  t.mock.timers.enable({apis:['setTimeout']});
  const pass=async ms=>{for(;ms>0;ms-=500){t.mock.timers.tick(500);for(let i=0;i<20;i++)await Promise.resolve();await new Promise(setImmediate);}};
  const writer=createLogger({endpoint:target,token:'cairn_b_test',service:'web',interval:500,onError:e=>errors.push(e)});
  for(let i=0;i<120;i++)assert.equal(writer.log('line '+i),true);
  await pass(120000);
  assert.equal(stored,0);
  assert.equal(errors.length,1); // told once
  assert.ok(calls<12,'attempts slow down: '+calls);
  online=true;
  events.dispatchEvent(new Event('online'));
  await pass(1000);
  assert.equal(stored,120);
  await writer.close();
});
test('browser OTLP close gives up while offline and says so',async t=>{
  t.mock.method(globalThis,'fetch',async ()=>{throw new TypeError('Failed to fetch');});
  t.mock.timers.enable({apis:['setTimeout']});
  const writer=createLogger({endpoint:target,token:'cairn_b_test',service:'web'});
  for(let i=0;i<60;i++)writer.log('line '+i);
  const closing=assert.rejects(writer.close(),/60 logs/);
  for(let i=0;i<40;i++){t.mock.timers.tick(500);await new Promise(setImmediate);}
  await closing;
  assert.equal(writer.log('late'),false);
});
test('browser OTLP recovers after an outage that filled the queue',async t=>{
  let down=true,stored=0;
  const errors=[];
  t.mock.method(globalThis,'fetch',async (_,opts)=>{
    if(down)return new Response('{}',{status:400});
    stored+=JSON.parse(opts.body).resourceLogs[0].scopeLogs[0].logRecords.length;
    return Response.json({});
  });
  const writer=createLogger({endpoint:target,token:'cairn_b_test',service:'web',interval:100,onError:e=>errors.push(e)});
  let taken=0;
  for(let i=0;i<400;i++)taken+=writer.log('line '+i);
  assert.equal(taken,306); // 50 on their way and a full queue
  await new Promise(resolve=>setTimeout(resolve,20));
  assert.equal(errors.length,1);
  down=false;
  await new Promise(resolve=>setTimeout(resolve,300));
  assert.equal(stored,256);
  assert.equal(errors.length,1);
  assert.equal(writer.log('again'),true);
  await writer.close();
  assert.equal(stored,257);
});
// A closing page: requests on their way never answer, and the browser refuses
// more than 64 KiB of keepalive bodies together.
function closing(t){
  const sent=[];
  let carried=0;
  t.mock.method(globalThis,'fetch',async (_,opts)=>{
    if(opts.keepalive&&(carried+=opts.body.length)>65536)throw new TypeError('keepalive quota');
    const records=JSON.parse(opts.body).resourceLogs[0].scopeLogs[0].logRecords;
    sent.push(...records.map(r=>({text:r.body.stringValue,keepalive:opts.keepalive})));
    return new Promise(()=>{});
  });
  return sent;
}
test('browser OTLP sends everything when the page closes',async t=>{
  const sent=closing(t);
  const writer=createLogger({endpoint:target,token:'cairn_b_test',service:'web',interval:100});
  writer.log('first');
  await new Promise(resolve=>setTimeout(resolve,130));
  assert.equal(sent.length,1);
  for(let i=0;i<150;i++)writer.log('line '+i);
  writer.log('crash');
  events.dispatchEvent(new Event('pagehide'));
  assert.equal(sent.length,152);
  assert.ok(sent.every(s=>s.keepalive));
  assert.equal(sent.at(-1).text,'crash');
});
test('browser OTLP sends what exceeds the keepalive allowance as well',t=>{
  const sent=closing(t);
  const writer=createLogger({endpoint:target,token:'cairn_b_test',service:'web'});
  for(let i=0;i<40;i++)writer.log('x'.repeat(3000));
  events.dispatchEvent(new Event('pagehide'));
  assert.equal(sent.length,40);
  assert.ok(sent.filter(s=>s.keepalive).length>=15);
});
test('browser OTLP sends when a phone hides the page, and repeats what failed',async t=>{
  let stored=0,calls=0;
  t.mock.method(globalThis,'fetch',async (_,opts)=>{
    if(++calls<3)throw new TypeError('Failed to fetch');
    stored+=JSON.parse(opts.body).resourceLogs[0].scopeLogs[0].logRecords.length;
    return Response.json({});
  });
  globalThis.document={visibilityState:'visible'};
  t.after(()=>{delete globalThis.document;});
  const writer=createLogger({endpoint:target,token:'cairn_b_test',service:'web',interval:60000});
  for(let i=0;i<49;i++)writer.log('line '+i);
  events.dispatchEvent(new Event('visibilitychange'));
  assert.equal(calls,0); // shown, not hidden
  document.visibilityState='hidden';
  events.dispatchEvent(new Event('visibilitychange'));
  assert.equal(calls,1);
  await writer.close();
  assert.equal(stored,49);
});
