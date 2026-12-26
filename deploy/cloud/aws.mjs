// AWS Lambda entry point aws.handler. Include forward.mjs in the package.
import {gunzipSync} from 'node:zlib';
import {fingerprint,forward,traceID} from './forward.mjs';

async function* records({owner,logGroup,logStream,logEvents}) {
  for (const item of logEvents) {
    if (!item.id || typeof item.message!=='string') throw new Error('Invalid CloudWatch Logs item');
    let data;
    try {data=JSON.parse(item.message);} catch { /* Unstructured logs keep their original text. */ }
    yield {
      log_id:'cw-'+await fingerprint([owner,logGroup,logStream,item.id]),
      timestamp:item.timestamp,message:item.message,
      level:data?.level || data?.severity,trace_id:traceID(data?.trace_id || data?.traceId),
      attributes:{provider:'aws',log_group:logGroup, log_stream:logStream, event_id:item.id}
    };
  }
}
export async function handler(event) {
  const bytes=Buffer.from(event.awslogs.data,'base64');
  const payload=JSON.parse(gunzipSync(bytes,{maxOutputLength:8*1024*1024}).toString('utf8'));
  if (payload.messageType==='CONTROL_MESSAGE') return {forwarded:0};
  if (payload.messageType!=='DATA_MESSAGE' || !Array.isArray(payload.logEvents))
    throw new Error('Invalid CloudWatch Logs subscription payload');
  return {forwarded:await forward(records(payload),process.env)};
}
