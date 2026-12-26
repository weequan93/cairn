// A public browser token grants a single service permission to append.
// Do not supply an admin, server collector, or AI credential to web clients.
const encoder = new TextEncoder();
const MAX_WAIT = 30000;
// While someone waits for a flush, this many failures in a row end the wait.
const FLUSH_TRIES = 4;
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
  let active, closed = false, stopped = false, timer, wake, failure;
  let submitted = 0, settled = 0, misses = 0, waiting = 0;
  const watchers = [];
  const changed = () => { for (const watcher of watchers.splice(0)) watcher(); };
  // Ends early when the network is back, the page goes away or someone flushes.
  const pause = ms => new Promise(resolve => {
    const done = early => { clearTimeout(id); wake=undefined; resolve(early); };
    const id = setTimeout(done,ms,false);
    wake = () => done(true);
  });
  function report(error) {
    if (waiting) failure ??= error;
    else try { onError(error); } catch {}
  }
  async function attempt(id, body) {
    const controller = new AbortController();
    const timeout = setTimeout(()=>controller.abort(),10000);
    try {
      const response = await fetch(host.origin+'/v1/logs',{
        method:'POST',mode:'cors',credentials:'omit',redirect:'error',referrerPolicy:'no-referrer',keepalive:true,
        signal:controller.signal,body,
        headers:{Authorization:'Bearer '+token,'Content-Type':'application/json','Idempotency-Key':id}
      });
      if (response.ok) {
        const result = await response.json();
        if (!result || typeof result!=='object' || Array.isArray(result))
          throw new Error('Cairn acknowledgement missing');
        return Number(result.partialSuccess?.rejectedLogRecords || 0) ? {refused:new Error('Cairn rejected browser log records')} : {};
      }
      const error = new Error('Cairn write failed with HTTP '+response.status);
      if (response.status!==408 && response.status!==429 && response.status<500) return {refused:error};
      return {error,after:1000*Number(response.headers.get('Retry-After')||0)};
    } catch(error) { return {error}; }
    finally { clearTimeout(timeout); }
  }
  // Keeps trying while Cairn cannot be reached: the queue holds what is logged
  // meanwhile. Only a refusal, or close() giving up, ends it.
  async function deliver(records) {
    const id = crypto.randomUUID();
    const body = JSON.stringify({resourceLogs:[{resource, scopeLogs:[{scope:{name:'cairn.browser'},logRecords:records}]}]});
    let wait = 1000;
    for (let failed=1;!stopped;failed++) {
      const {refused,error,after} = await attempt(id,body);
      if (refused) throw refused;
      if (!error) return;
      misses++;
      changed();
      // Once for each outage: a wrong address or a blocked request shows here only.
      if (failed===FLUSH_TRIES && !waiting) report(error);
      if (stopped) return;
      wait = await pause(Math.min(MAX_WAIT,Math.max(wait,after||0))) ? 1000 : Math.min(wait*2,MAX_WAIT);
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
      try { await deliver(records); }
      catch(error) { report(error); return; }
      finally { settled+=records.length; changed(); }
    }
  }
  function start() {
    clearTimeout(timer);
    timer=undefined;
    if (active || !queue.length) return;
    active=drain().finally(()=>{
      active=undefined;
      // What a refused delivery left behind goes with the next one.
      if (queue.length) timer ??= setTimeout(start,interval);
    });
  }
  // Waits for what has been logged so far. Fails after several failed attempts
  // in a row, while the logs stay queued.
  async function flush() {
    const target=submitted;
    let seen=settled, missed=misses;
    waiting++;
    wake?.();
    start();
    try {
      while (settled<target && !failure) {
        await new Promise(resolve=>watchers.push(resolve));
        if (settled!==seen) { seen=settled; missed=misses; }
        else if (misses-missed>=FLUSH_TRIES) throw new Error('Cairn could not be reached, '+(target-settled)+' logs are waiting');
      }
      if (failure) throw failure;
    } finally { if (!--waiting) failure=undefined; }
  }
  function background() {
    wake?.();
    start();
  }
  async function close() {
    closed=true;
    try { await flush(); }
    finally {
      removeEventListener('pagehide',background);
      removeEventListener('online',background);
      if (submitted-settled && active) { stopped=true; queue.length=0; wake?.(); }
    }
  }
  addEventListener('online',background);
  addEventListener('pagehide',background);
  function log(message, {level='INFO',traceId,fields={}}={}) {
    if (closed || queue.length>=capacity) return false;
    if (traceId && !/^[a-fA-F0-9]{32}$/.test(traceId)) throw new Error('Use a 32-hex-digit traceId');
    const record={timeUnixNano:String(Date.now())+'000000',severityText:String(level),traceId,
      body:{stringValue:String(message)},attributes:attributes({...fields,log_id:crypto.randomUUID()})};
    const size=encoder.encode(JSON.stringify(record)).length+1;
    if(size>48000) return false;
    queue.push({record,size});
    submitted++;
    if (queue.length>=50) start();
    else if (!active) timer ??= setTimeout(start,interval);
    return true;
  }
  return {log,flush,close};
}
