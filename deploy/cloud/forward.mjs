const encoder = new TextEncoder();
const wait = ms => new Promise(resolve => setTimeout(resolve, ms));

export async function fingerprint(value) {
  const result = await crypto.subtle.digest('SHA-256', encoder.encode(JSON.stringify(value)));
  return Array.from(new Uint8Array(result), byte=>byte.toString(16).padStart(2,'0')).join('');
}

async function commit(target, token, batch) {
  const body=batch.join('\n')+'\n';
  const id=await fingerprint(body);
  for (let attempt=0; attempt<4; attempt++) {
    let response,report;
    try {
      response=await fetch(target,{
        method:'POST', body, redirect:'error',signal:AbortSignal.timeout(10000),
        headers:{Authorization:'Bearer '+token, 'Content-Type':'application/x-ndjson','Idempotency-Key':id}
      });
      if(response.ok)report=await response.json();
    } catch {
      response=undefined;
      if (attempt===3) throw new Error('Cairn endpoint unavailable');
    }
    if (response?.ok) {
      if (report.rejected || report.accepted+report.duplicates!==batch.length)
        throw new Error('Cairn reports partial ingestion. Inspect log sizes and service binding.');
      return;
    }
    if (response?.status===413 && batch.length>1) {
      const split=Math.ceil(batch.length/2);
      await commit(target,token,batch.slice(0,split));
      return commit(target,token,batch.slice(split));
    }
    if (response && response.status!==408 && response.status!==429 && response.status<500)
      throw new Error('Cairn rejected this batch with HTTP '+response.status);
    if (attempt===3) throw new Error('Cairn retry budget exhausted');
    const seconds=Number(response?.headers.get('Retry-After'))||0;
    await wait(Math.min(10000,Math.max(seconds*1000,500*(2**attempt))));
  }
}

export async function forward(records, {CAIRN_URL,CAIRN_WRITE_TOKEN,CAIRN_SERVICE}) {
  const u=new URL(CAIRN_URL);
  if ((u.protocol!=='https:' && !(u.protocol==='http:' && ['localhost','127.0.0.1','[::1]'].includes(u.hostname))) ||
      u.username || u.password || u.search || u.hash || u.pathname!=='/' || !CAIRN_WRITE_TOKEN || !CAIRN_SERVICE)
    throw new Error('Configure an HTTPS Cairn origin, service and write credential');
  const target=u.origin+'/ingest/ndjson';
  let batch=[],size=0,recordsSent=0;
  for await(const record of records) {
    const line=JSON.stringify({...record,service:CAIRN_SERVICE});
    const n=encoder.encode(line).byteLength+1;
    if (batch.length && (batch.length>=250 || n+size>1024*1024)) {
      await commit(target,CAIRN_WRITE_TOKEN,batch);
      batch=[];size=0;
    }
    batch.push(line);
    size+=n;
    recordsSent++;
  }
  if(batch.length) await commit(target,CAIRN_WRITE_TOKEN,batch);
  return recordsSent;
}
