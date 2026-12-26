// A public browser token grants a single service permission to append.
// Do not supply an admin, server collector, or AI credential to web clients.
const encoder = new TextEncoder();
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
function value(input, depth = 0) {
  if (depth > 8) throw new Error('Attribute nesting exceeds 8 levels');
  if (typeof input === 'boolean') return {boolValue:input};
  if (Number.isFinite(input)) return {doubleValue:input};
  if (Array.isArray(input)) return {arrayValue:{values:input.map(x=>value(x, depth+1))}};
  if (input && typeof input === 'object') return {kvlistValue:{values:attributes(input,depth+1)}};
  return {stringValue:String(input)};
}
const attributes = (obj, depth = 0) => Object.entries(obj).map(([key,v])=>({key,value:value(v, depth)}));

export function createLogger({endpoint, token, service, interval=2000, capacity=256, onError=()=>{}}) {
  const host = new URL(endpoint);
  if ((host.protocol !== 'https:' && !(host.protocol === 'http:' && ['localhost','127.0.0.1','[::1]'].includes(host.hostname))) ||
      host.username || host.password || host.pathname !== '/' || host.search || host.hash) {
    throw new Error('Use an HTTPS origin or a local test address');
  }
  if (!/^cairn_b_[a-zA-Z0-9_-]+$/.test(token) || typeof service !== 'string' || !service.trim() || encoder.encode(service).length>128)
    throw new Error('A browser write key and service are required');
  if (!Number.isInteger(capacity) || capacity<1 || capacity>4096 || !Number.isInteger(interval) || interval<100 || interval>60000)
    throw new Error('Invalid queue capacity or flush interval');
  const queue = [];
  const resource = {attributes:attributes({'service.name':service})};
  let active, closed = false, timer;
  async function deliver(records) {
    const id = crypto.randomUUID();
    const body = JSON.stringify({resourceLogs:[{resource, scopeLogs:[{scope:{name:'cairn.browser'},logRecords:records}]}]});
    for (let attempt=0;attempt<4;attempt++) {
      let response, result;
      const controller = new AbortController();
      const timeout = setTimeout(()=>controller.abort(),10000);
      try {
        response = await fetch(host.origin+'/v1/logs',{
          method:'POST',mode:'cors',credentials:'omit',redirect:'error',referrerPolicy:'no-referrer',keepalive:true,
          signal:controller.signal,body,
          headers:{Authorization:'Bearer '+token,'Content-Type':'application/json','Idempotency-Key':id}
        });
        if (response.ok) {
          result = await response.json();
          if (!result || typeof result!=='object' || Array.isArray(result))
            throw new Error('Cairn acknowledgement missing');
        }
      } catch(error) {
        if (attempt===3) throw error;
        response = undefined;
      } finally { clearTimeout(timeout); }
      if (response?.ok) {
        if (Number(result.partialSuccess?.rejectedLogRecords || 0))
          throw new Error('Cairn rejected browser log records');
        return;
      }
      if (response && response.status!==408 && response.status!==429 && response.status<500)
        throw new Error('Cairn write failed with HTTP '+response.status);
      if (attempt===3) throw new Error('Cairn write retry limit reached');
      await sleep(Math.min(30000,Math.max(1000*(2**attempt),1000*Number(response?.headers.get('Retry-After')||0))));
    }
  }
  async function drain() {
    while (queue.length) {
      let bytes=0;
      const records=[];
      while (queue.length && records.length<50 && bytes+queue[0].size<56000) {
        const {record,size}=queue.shift();
        records.push(record);
        bytes+=size;
      }
      await deliver(records);
    }
  }
  function flush() {
    clearTimeout(timer);
    timer=undefined;
    if (!active) active=drain().finally(()=>{
      active=undefined;
      // What a failed delivery left behind goes with the next one.
      if (queue.length) timer ??= setTimeout(background,interval);
    });
    return active;
  }
  function background() {
    clearTimeout(timer);
    timer=undefined;
    // The delivery in progress takes the queue along and reports its own failure.
    if (!active) flush().catch(onError);
  }
  addEventListener('pagehide',background);
  function log(message, {level='INFO',traceId,fields={}}={}) {
    if (closed || queue.length>=capacity) return false;
    if (traceId && !/^[a-fA-F0-9]{32}$/.test(traceId)) throw new Error('Use a 32-hex-digit traceId');
    const record={timeUnixNano:String(Date.now())+'000000',severityText:String(level),traceId,
      body:{stringValue:String(message)},attributes:attributes({...fields,log_id:crypto.randomUUID()})};
    const size=encoder.encode(JSON.stringify(record)).length+1;
    if(size>48000) return false;
    queue.push({record,size});
    timer ??= setTimeout(background,interval);
    if (queue.length>=50) background();
    return true;
  }
  return {log,flush,close(){closed=true;removeEventListener('pagehide',background);return flush();}};
}
