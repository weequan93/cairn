// Local console uploads use the same receipt and retry semantics as the CLI.
// A stable key survives an ambiguous response. Only a definitive 413 can
// change the boundaries of a batch.
const encoder=new TextEncoder();

function pause(ms,signal) {
  return new Promise((resolve,reject)=>{
    signal.throwIfAborted();
    const cancel=()=>{clearTimeout(timer);reject(signal.reason);};
    const timer=setTimeout(()=>{
      signal.removeEventListener('abort',cancel);
      resolve();
    },ms);
    signal.addEventListener('abort',cancel,{once:true});
  });
}

function retryDelay(value,attempt){
  if(value){
    const ms=/^\d+$/.test(value)?Number(value)*1000:Date.parse(value)-Date.now();
    if(ms>0)return Math.min(30000,ms);
  }
  return 1000*2**attempt;
}

export async function ingest(token,service,body,kind,id,signal,expected=1,sourceID=''){
  const params=new URLSearchParams({service});
  if(sourceID)params.set('source_id',sourceID);
  if(id)params.set('history','true');
  const headers={
    Authorization:'Bearer '+token,
    'Content-Type':kind==='text'?'text/plain;charset=UTF-8':'application/x-ndjson',
    'Idempotency-Key':id||'test-'+Array.from(crypto.getRandomValues(new Uint8Array(16)),v=>v.toString(16).padStart(2,'0')).join('')
  };
  for(let attempt=0;attempt<5;attempt++){
    signal.throwIfAborted();
    const controller=new AbortController();
    const abort=()=>controller.abort();
    const timer=setTimeout(abort,45000);
    signal.addEventListener('abort',abort,{once:true});
    let response,data;
    try {
      response=await fetch('/ingest/'+kind+'?'+params,{
        method:'POST',body,headers,signal:controller.signal,credentials:'omit',redirect:'error'
      });
      const raw=await response.text();
      try { data=JSON.parse(raw); } catch {
        if(response.ok && attempt<4)response=undefined;
      }
    } catch {
      signal.throwIfAborted();
      response=undefined;
    } finally {
      clearTimeout(timer);
      signal.removeEventListener('abort',abort);
    }
    if(response?.ok){
      const totals=[data?.accepted,data?.duplicates,data?.rejected];
      const truncated=data?.truncated??0;
      if(!totals.every(v=>Number.isSafeInteger(v)&&v>=0)||totals[0]+totals[1]+totals[2]!==expected||
         !Number.isSafeInteger(truncated)||truncated<0||truncated>totals[0])
        throw new Error('接收结果不完整，请核对日志并用相同文件重试。');
      // Logs past retention are skipped. Any other refusal needs a look.
      const expired=data.expired??0;
      if(!Number.isSafeInteger(expired)||expired<0||expired>data.rejected)
        throw new Error('接收结果不完整，请核对日志并用相同文件重试。');
      if(data.rejected===expired)return data;
    }
    const status=response?.status;
    if(attempt<4&&(!response||status===408||status===429||status>=500)){
      await pause(retryDelay(response?.headers.get('Retry-After'),attempt),signal);
      continue;
    }
    const reason=data?.code==='SOURCE_MISMATCH'?'密钥不属于所选数据源，请核对并重新输入。':data?.errors?.join(' · ')||data?.message||
      (response?'写入失败，请检查密钥、时间和文件格式。':'网络连接失败，请检查接入地址和服务状态。');
    throw Object.assign(new Error(reason),{status});
  }
}

export async function uploadFile(file,format,service,token,signal,progress,sourceID=''){
  if(!file.size)throw new Error('文件是空的。');
  if(file.size>32*1024*1024)throw new Error('文件大于 32 MiB，请使用 cairn upload 导入。');
  if(!crypto.subtle)throw new Error('请通过 HTTPS 或本机回环地址访问控制台，再上传文件。');
  let accepted=0, duplicates=0, truncated=0, expired=0, batch=[], size=0;
  async function send(lines){
    if(!lines.length)return;
    const start=lines[0].number;
    const body=lines.map(item=>item.text).join('\n')+'\n';
    const hash=await crypto.subtle.digest('SHA-256',encoder.encode(format+'|'+service+'|'+start+'|'+body));
    const id='file-'+Array.from(new Uint8Array(hash),n=>n.toString(16).padStart(2,'0')).join('');
    try {
      const r=await ingest(token,service,body,format,id,signal,lines.length,sourceID);
      accepted+=r.accepted;
      duplicates+=r.duplicates;
      truncated+=r.truncated||0;
      expired+=r.expired||0;
      progress(accepted,duplicates,truncated,expired);
    } catch(err){
      if(err.status===413&&lines.length>1){
        const half=Math.floor(lines.length/2);
        await send(lines.slice(0,half));
        await send(lines.slice(half));
      }else{
        signal.throwIfAborted();
        throw new Error(`从第 ${start+1} 行开始的批次未全部确认。${err.message}`);
      }
    }
  }
  // Split a bounded decoded string without allocating an array entry for
  // every blank line in a file. Validate UTF-8 before submitting any rows.
  let text;
  try { text=new TextDecoder('utf-8',{fatal:true}).decode(await file.arrayBuffer()); }
  catch { throw new Error('请检查文件权限并使用 UTF-8 编码。'); }
  const source=/[^\n]*\n|[^\n]+$/g;
  let match,number=-1;
  while((match=source.exec(text))){
    signal.throwIfAborted();
    number++;
    const line=match[0].replace(/\r?\n$/,'');
    if(!line.trim())continue;
    const length=encoder.encode(line).byteLength+1;
    if(batch.length>=500||size+length>1024*1024){
      await send(batch);
      batch=[];size=0;
    }
    batch.push({number,text:line});size+=length;
  }
  await send(batch);
  if(!accepted&&!duplicates&&expired)throw new Error(`文件中的 ${expired} 条日志都早于保留期，没有导入。请核对日志时间；要保留更久，可更换套餐或调整保留期。`);
  if(!accepted&&!duplicates)throw new Error('未找到日志，请检查文件。');
  return {accepted,duplicates,...(truncated&&{truncated}),...(expired&&{expired})};
}
