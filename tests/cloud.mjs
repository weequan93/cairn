import assert from 'node:assert/strict';
import {gzipSync} from 'node:zlib';
import {handler} from '../deploy/cloud/aws.mjs';
import consumer from '../deploy/cloud/cloudflare.mjs';
const encoded=body=>({awslogs:{data:gzipSync(JSON.stringify(body)).toString('base64')}});
assert.deepEqual(await handler(encoded({messageType:'CONTROL_MESSAGE'})),{forwarded:0});
const timestamp=Date.now();
const cloudwatch=encoded({owner:'demo',logGroup:'group',logStream:'stream',messageType:'DATA_MESSAGE',
  logEvents:[{id:'event-1',timestamp,message:JSON.stringify({level:'INFO',trace_id:'cloud-check',msg:'cloudwatch event'})}]});
const invocation={outcome:'exception',eventTimestamp:timestamp,scriptName:'producer',
  event:{request:{url:'https://secret.example/',headers:{'cf-ray':'cloud-check',cookie:'exclude-this'}}},
  logs:[{message:['edge',1],level:'log',timestamp}],exceptions:[{name:'TypeError',message:'example',timestamp:timestamp+1}]};
for (let i=0;i<2;i++){
  assert.equal((await handler(cloudwatch)).forwarded,1);
  const promises=[];
  await consumer.tail([invocation, {scriptName:"scheduled",eventTimestamp:timestamp,outcome:"ok",logs:[{message:["tick"],level:"info",timestamp}]}],process.env,{waitUntil:p=>promises.push(p)});
  assert.deepEqual(await Promise.all(promises),[3]);
}
