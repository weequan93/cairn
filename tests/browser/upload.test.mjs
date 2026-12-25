import assert from 'node:assert/strict';
import {test} from 'node:test';
import {ingest, uploadFile} from '../../console/upload.js';

const file=(text)=>new File([text],'sample.ndjson');
const upload=(text,notify=()=>{})=>uploadFile(file(text),'ndjson','payments','source-secret',new AbortController().signal,notify);
const ack=(accepted,duplicates=0,rejected=0)=>Response.json({accepted,duplicates,rejected});

test('bind uploads to the selected source and report clipped rows',async t=>{
  let count=0;
  t.mock.method(globalThis,'fetch',async path=>{
    const url=new URL(path,'http://localhost');
    assert.equal(url.searchParams.get('source_id'),'src_example');
    return ++count===1?Response.json({accepted:1,rejected:0,duplicates:0,truncated:1}):
      Response.json({code:'SOURCE_MISMATCH'},{status:403});
  });
  const send=()=>uploadFile(file('{}'),'ndjson','payments','write',new AbortController().signal,()=>{},'src_example');
  assert.deepEqual(await send(),{accepted:1,duplicates:0,truncated:1});
  await assert.rejects(send(),/密钥不属于所选数据源/);
});

test('a dropped response preserves the same idempotency key and byte sequence',async t=>{
  let first;
  const mock=t.mock.method(globalThis,'fetch',async (path,options)=>{
    assert.match(path,/^\/ingest\/ndjson\?service=payments&history=true$/);
    assert.equal(options.credentials,'omit');
    const packet=[options.body,options.headers['Idempotency-Key']];
    if(!first){
      first=packet;
      throw new TypeError('lost response');
    }
    assert.deepEqual(packet,first);
    return ack(0,2);
  });
  assert.deepEqual(await upload('{"a":1}\r\n\n{"b":2}\n'),{accepted:0,duplicates:2});
  assert.equal(mock.mock.callCount(),2);
  assert.equal(first[0],'{"a":1}\n{"b":2}\n');
  assert.match(first[1],/^file-[a-f0-9]{64}$/);
});

test('retry incomplete JSON with the original file boundaries and key',async t=>{
  const sent=[];
  t.mock.method(globalThis,'fetch',async (_,options)=>{
    sent.push([options.headers['Idempotency-Key'],options.body]);
    return sent.length===1?new Response('{"accepted":'):ack(0,2);
  });
  assert.deepEqual(await upload('{}\n{}\n'),{accepted:0,duplicates:2});
  assert.equal(sent.length,2);
  assert.deepEqual(sent[0],sent[1]);
});

test('keep the relative order and split only definitive 413 responses',async t=>{
  const accepted=[], ids=new Set();
  t.mock.method(globalThis,'fetch',async (_,options)=>{
    const key=options.headers['Idempotency-Key'];
    assert(!ids.has(key));ids.add(key);
    const lines=options.body.trim().split('\n');
    if(lines.length>2)return Response.json({message:'split'},{status:413});
    accepted.push(...lines);
    return ack(lines.length);
  });
  const rows=['{"a":0}','{"a":1}','{"a":2}','{"a":3}','{"a":4}'];
  assert.deepEqual(await upload(rows.join('\n')),{accepted:5,duplicates:0});
  assert.deepEqual(accepted,rows);
  assert.equal(ids.size,5);
});

test('report which batch failed and preserve partial progress',async t=>{
  const progress=[];
  let calls=0;
  t.mock.method(globalThis,'fetch',async()=>++calls===1?ack(500):ack(0,0,1));
  await assert.rejects(upload('{}\n'.repeat(500)+'bad',(a,d)=>progress.push([a,d])),/501 行/);
  assert.equal(calls,2);
  assert.deepEqual(progress,[[500,0]]);
});

test('malformed receipts and unreadable files never report success',async t=>{
  const fn=t.mock.method(globalThis,'fetch',async()=>ack(1));
  await assert.rejects(upload('{}\n{}\n'),/接收结果不完整/);
  await assert.rejects(upload(new Uint8Array([0xff])),/UTF-8/);
  await assert.rejects(upload(' \n\n'),/未找到日志/);
  assert.equal(fn.mock.callCount(),1);
});

test('closing the dialog interrupts Retry-After and prevents further sends',async t=>{
  const controller=new AbortController();
  const mock=t.mock.method(globalThis,'fetch',async ()=>{
    setTimeout(()=>controller.abort(),30);
    return Response.json({message:'busy'},{status:429,headers:{'Retry-After':'10'}});
  });
  await assert.rejects(ingest('one-off','payments','{}','ndjson','sample',controller.signal),{name:'AbortError'});
  assert.equal(mock.mock.callCount(),1);
});

test('logs past retention are skipped, other refusals still stop the import',async t=>{
  let reply;
  t.mock.method(globalThis,'fetch',async()=>Response.json(reply));
  reply={accepted:1,duplicates:0,rejected:1,expired:1};
  let seen;
  assert.deepEqual(await upload('{}\n{}\n',(...totals)=>{seen=totals;}),{accepted:1,duplicates:0,expired:1});
  assert.deepEqual(seen,[1,0,0,1]);
  reply={accepted:0,duplicates:0,rejected:2,expired:2};
  await assert.rejects(upload('{}\n{}\n'),/早于保留期/);
  reply={accepted:0,duplicates:0,rejected:2,expired:1,errors:['bad time']};
  await assert.rejects(upload('{}\n{}\n'),/bad time/);
  reply={accepted:2,duplicates:0,rejected:0,expired:1};
  await assert.rejects(upload('{}\n{}\n'),/接收结果不完整/);
});
