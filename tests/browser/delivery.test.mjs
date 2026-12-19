import assert from 'node:assert/strict';
import {test} from 'node:test';
import {createLogger} from '../../sdk/browser/index.js';
import {forward} from '../../deploy/cloud/forward.mjs';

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
