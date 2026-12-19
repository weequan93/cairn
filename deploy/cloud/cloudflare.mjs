// Cloudflare Tail Worker. Bind CAIRN_WRITE_TOKEN as a Worker secret.
// Never forward the request URL, body, cookies or headers.
import {fingerprint,forward} from './forward.mjs';

async function* records(events) {
  for (const invocation of events) {
    const {scriptName,outcome,eventTimestamp,logs=[],exceptions=[]}=invocation;
    const headers=invocation.event?.request?.headers;
    // Scheduled and queue events may lack a request. Keep delivery retries
    // stable when the platform gives us an invocation time.
    const trace=headers?.['cf-ray'] || headers?.['CF-Ray'] ||
      (eventTimestamp!=null ? (await fingerprint([scriptName,eventTimestamp,outcome,logs,exceptions])).slice(0,32) : crypto.randomUUID());
    let index=0;
    const entries=[...logs,...exceptions.map(e=>({timestamp:e.timestamp,level:'error',message:[e.name,e.message]}))];
    if(!entries.length && outcome!=='ok')entries.push({message:['Worker invocation',outcome],level:'error'});
    for(const item of entries) {
      const parts=Array.isArray(item.message)?item.message:[item.message];
      const message=parts.map(x=>typeof x==='string'?x:JSON.stringify(x)).join(' ');
      yield {
        log_id:'cf-'+await fingerprint([scriptName,trace,eventTimestamp,index++]),
        timestamp:item.timestamp||eventTimestamp,trace_id:trace,
        level:item.level==='log'?'INFO':item.level,message,
        attributes:{provider:'cloudflare',script:scriptName,outcome}
      };
    }
  }
}

export default {async tail(events,env,ctx) {ctx.waitUntil(forward(records(events),env));}};
