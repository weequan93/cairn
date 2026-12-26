'use strict';

const {randomUUID} = require('node:crypto');
const {Writable} = require('node:stream');
const {StringDecoder} = require('node:string_decoder');
const {isNativeError} = require('node:util/types');

const MIB = 1024 * 1024;
const pinoLevels = {10:'TRACE',20:'DEBUG',30:'INFO',40:'WARN',50:'ERROR',60:'FATAL'};
const MAX_WAIT = 30000;
// While someone waits for a flush, this many failures in a row end the wait.
const FLUSH_TRIES = 4;
class EventTooLarge extends Error {}

// What JSON cannot hold must not cost the log: big numbers, cycles and values
// that fail to convert become text.
function plain(value, parents = []) {
  if (typeof value === 'bigint' || typeof value === 'symbol' || typeof value === 'function') return String(value);
  if (!value || typeof value !== 'object') return value;
  if (parents.includes(value)) return '[Circular]';
  if (parents.length >= 20) return '[Too deep]';
  const next = [...parents, value];
  try {
    if (typeof value.toJSON === 'function') return plain(value.toJSON(), next);
    if (Array.isArray(value)) return value.map(item => plain(item, next));
    return Object.fromEntries(Object.keys(value).map(key => {
      try { return [key, plain(value[key], next)]; }
      catch { return [key, '[Unreadable]']; }
    }));
  } catch { return '[Unreadable]'; }
}
function encode(event) {
  try { return JSON.stringify(event); }
  catch { return JSON.stringify({...event, attributes:plain(event.attributes)}); }
}

function winstonError(info) {
  if (isNativeError(info)) return info;
  if (isNativeError(info.message)) return info.message;
  // logger.error('description', error) puts the original in SPLAT.
  // Only use it if Winston kept the message and stack visible after formatting.
  const args = info[Symbol.for('splat')];
  const first = Array.isArray(args) && args[0];
  if (isNativeError(first) && typeof first.message === 'string' && first.message &&
      typeof info.message === 'string' && info.message.endsWith(' ' + first.message) &&
      typeof info.stack === 'string' && info.stack === first.stack) return first;
  return null;
}

// JSON.stringify omits non-enumerable error messages, names and stacks.
function winstonFields(info, original, includeStack) {
  const error = winstonError(info);
  let attributes = original;
  for (const key of ['err', 'error', 'exception']) {
    const value = original[key];
    if (!isNativeError(value)) continue;
    // Retain enumerable metadata (e.g. code) and the original field path.
    if (attributes === original) attributes = {...original};
    const fields = {...value, message:value.message};
    if (!Object.hasOwn(fields, 'type')) fields.type = value.name;
    if (includeStack) fields.stack = value.stack;
    attributes[key] = fields;
  }
  if (error) {
    if (attributes === original) attributes = {...original};
    if (!Object.hasOwn(attributes, 'exception.message')) attributes['exception.message'] = error.message;
    if (!Object.hasOwn(attributes, 'exception.type')) attributes['exception.type'] = error.name;
    if (includeStack && !Object.hasOwn(attributes, 'exception') && !Object.hasOwn(attributes, 'stack')) {
      attributes.exception = error.stack;
    }
  }
  return attributes;
}

function logWinston(add, info) {
  const {level, message, timestamp, trace_id, log_id, ...attributes} = info;
  const options = {level, timestamp, trace_id, log_id};
  // Prefer the stack, then the message alone. Only a size rejection
  // before enqueueing may fall back to a smaller representation.
  for (const includeStack of [true, false]) {
    const fields = winstonFields(info, attributes, includeStack);
    if (fields === attributes) break;
    try {
      return add(message, {...options, attributes:fields});
    } catch (error) {
      if (!(error instanceof EventTooLarge)) throw error;
    }
  }
  return add(message, {...options, attributes});
}

class Client {
  #target;
  #token;
  #service;
  #queue = [];
  #bytes = 0;
  #capacity;
  #interval;
  #timer;
  #draining = false;
  #failure;
  #closed = false;
  #closing;
  #submitted = 0;
  #settled = 0;
  #misses = 0; // failed attempts so far
  #waiting = 0; // flushes in progress
  #hurry = false;
  #stopped = false;
  #sleep;
  #watchers = [];
  #onError;

  constructor(service, {url = process.env.CAIRN_URL || 'http://127.0.0.1:4318',
                        token = process.env.CAIRN_WRITE_TOKEN, capacity = 2048,
                        interval = 500, allowHttp = false, onError = () => {}} = {}) {
    const endpoint = new URL(url);
    if (!['http:', 'https:'].includes(endpoint.protocol) || endpoint.pathname !== '/' ||
        endpoint.username || endpoint.password || /[?#\\\r\n]/.test(url)) {
      throw new Error('Provide an HTTP(S) origin');
    }
    if (!allowHttp && endpoint.protocol !== 'https:' &&
        !['localhost', '127.0.0.1', '[::1]'].includes(endpoint.hostname)) {
      throw new Error('Use HTTPS for a remote endpoint');
    }
    if (!service?.trim() || Buffer.byteLength(service) > 128 || !token?.trim()) {
      throw new Error('Set the service and write token');
    }
    if (!Number.isInteger(capacity) || capacity < 1 || capacity > 100000 ||
        !Number.isInteger(interval) || interval < 1 || interval > 3600000) {
      throw new Error('Invalid capacity or flush interval');
    }
    if (typeof onError !== 'function') throw new Error('onError must be a function');
    this.#onError = onError;
    this.#target = endpoint.origin + '/ingest/ndjson';
    this.#service = service;
    this.#token = token;
    this.#capacity = capacity;
    this.#interval = interval;
  }

  // Returns '' when the log could not be queued. Logging must not break the
  // application, so onError and the next flush() or close() report it.
  log(message, options = {}) {
    try { return this.#add(message, options); }
    catch (error) {
      if (this.#closed) throw error;
      this.#lost(error);
      return '';
    }
  }

  #add(message, {level = 'INFO', timestamp = new Date(), attributes = {},
                 trace_id = '', log_id = Date.now() + '-' + randomUUID()} = {}) {
    if (this.#closed) throw new Error('Client closed');
    const time = new Date(timestamp);
    const event = {log_id, level, service: this.#service, trace_id,
      timestamp: (Number.isNaN(time.getTime()) ? new Date() : time).toISOString(), message: String(message), attributes};
    const raw = Buffer.from(encode(event) + '\n');
    if (raw.length > 480 * 1024) throw new EventTooLarge('Event exceeds 480 KiB');
    if (this.#bytes + raw.length > 8 * MIB || this.#queue.length >= this.#capacity) {
      throw new Error('Cairn queue full');
    }
    this.#queue.push(raw);
    this.#submitted++;
    this.#bytes += raw.length;
    if (this.#queue.length >= 200 || this.#bytes >= MIB) {
      this.#start();
    } else if (!this.#timer && !this.#draining) {
      this.#timer = setTimeout(() => this.#start(), this.#interval);
      this.#timer.unref();
    }
    return log_id;
  }

  #lost(error) {
    this.#failure ??= error;
    try { this.#onError(error); } catch {}
  }

  #start() {
    clearTimeout(this.#timer);
    this.#timer = undefined;
    if (this.#draining || !this.#queue.length) return;
    this.#draining = true;
    this.#drain().finally(() => {
      this.#draining = false;
      if (this.#queue.length) this.#start();
    });
  }

  async #drain() {
    while (this.#queue.length) {
      const parts = [];
      let size = 0;
      while (this.#queue.length && parts.length < 200 && size + this.#queue[0].length <= MIB) {
        const part = this.#queue.shift();
        parts.push(part);
        size += part.length;
      }
      this.#bytes -= size;
      await this.#deliver(Buffer.concat(parts, size), parts.length);
      this.#settled += parts.length;
      this.#changed();
    }
  }

  // Keeps trying while Cairn cannot be reached: the queue holds what is logged
  // meanwhile. Only a refusal, or close() giving up, ends it.
  async #deliver(body, count) {
    const key = randomUUID();
    let wait = 250;
    while (!this.#stopped) {
      const failed = await this.#attempt(body, count, key);
      if (!failed) return;
      if (!failed.again) {
        this.#lost(failed.error);
        return;
      }
      this.#misses++;
      this.#changed(failed.error);
      await this.#pause(Math.max(wait, failed.after || 0));
      wait = this.#hurry ? 250 : Math.min(wait * 2, MAX_WAIT);
      this.#hurry = false;
    }
  }

  async #attempt(body, count, key) {
    let response;
    try {
      response = await fetch(this.#target, {
        method: 'POST', body, redirect: 'manual', signal: AbortSignal.timeout(10000),
        headers: {Authorization:'Bearer ' + this.#token, 'Content-Type':'application/x-ndjson', 'Idempotency-Key':key}
      });
    } catch (error) { return {error, again:true}; }
    if (response.status === 200) {
      // A transport can drop after headers even when the write committed.
      let ack;
      try { ack = await response.json(); }
      catch { return {error:new Error('Unreadable batch acknowledgement'), again:true}; }
      if (ack.rejected || ack.accepted + ack.duplicates !== count) {
        return {error:new Error('Incomplete batch acknowledgement')};
      }
      return ack.truncated ? {error:new Error('Server truncated fields in accepted records')} : undefined;
    }
    await response.body?.cancel().catch(() => {});
    const error = new Error('Cairn returned HTTP ' + response.status);
    if (response.status !== 408 && response.status !== 429 && response.status < 500) return {error};
    const retry = Number(response.headers.get('Retry-After'));
    return {error, again:true, after:retry > 0 ? 1000 * Math.min(30, retry) : 0};
  }

  // Waiting for Cairn alone does not keep the process running. A flush does.
  #pause(ms) {
    if (this.#stopped || this.#hurry) return;
    return new Promise(resolve => {
      const done = () => { clearTimeout(timer); this.#sleep = undefined; resolve(); };
      const timer = setTimeout(done, ms);
      if (!this.#waiting) timer.unref();
      this.#sleep = done;
    });
  }

  #changed(error) {
    for (const watcher of this.#watchers.splice(0)) watcher(error);
  }

  // Waits for what has been logged so far. Fails after several failed attempts
  // in a row, while the logs stay queued.
  async #wait() {
    const target = this.#submitted;
    let settled = this.#settled, misses = this.#misses;
    this.#waiting++;
    this.#hurry = this.#draining;
    this.#sleep?.();
    this.#start();
    try {
      while (this.#settled < target) {
        const error = await new Promise(resolve => this.#watchers.push(resolve));
        if (this.#settled !== settled) {
          settled = this.#settled;
          misses = this.#misses;
        } else if (this.#misses - misses >= FLUSH_TRIES) throw error;
      }
    } finally { this.#waiting--; }
  }

  #report() {
    const error = this.#failure;
    this.#failure = undefined;
    if (error) throw error;
  }

  async flush() {
    await this.#wait();
    this.#report();
  }

  close() {
    this.#closed = true;
    this.#closing ??= this.#finish();
    return this.#closing;
  }

  async #finish() {
    try { await this.#wait(); }
    catch (error) {
      this.#stopped = true;
      const left = this.#submitted - this.#settled;
      this.#queue = [];
      this.#bytes = 0;
      this.#sleep?.();
      throw new Error(`Cairn could not be reached, ${left} logs were not sent`, {cause:error});
    }
    this.#report();
  }

  // The stream never fails: an unhandled stream error would end the application.
  // Problems reach onError and close().
  pino() {
    const client = this;
    const decoder = new StringDecoder('utf8');
    let pending = '';
    let skipping = false;
    function log(line) {
      if (!line.trim()) return;
      let fields;
      try { fields = JSON.parse(line); } catch {}
      if (!fields || typeof fields !== 'object' || Array.isArray(fields)) {
        try { client.#add(line); } catch (error) { client.#lost(error); }
        return;
      }
      const {level, time, msg, trace_id, log_id, ...attributes} = fields;
      const options = {level:pinoLevels[level] || level, timestamp:time, trace_id, log_id};
      try { client.#add(msg ?? '', {...options, attributes}); }
      catch (error) {
        client.#lost(error);
        if (!(error instanceof EventTooLarge)) return;
        // Keep the start of a log that is too large.
        try { client.#add(String(msg ?? '').slice(0, 65536), {...options, attributes:{oversized:line.slice(0, 4096)}}); }
        catch {}
      }
    }
    return new Writable({
      write(chunk, encoding, done) {
        const lines = (pending + decoder.write(chunk)).split('\n');
        pending = lines.pop();
        if (skipping && lines.length) {
          lines.shift(); // the end of the line given up below
          skipping = false;
        }
        for (const line of lines) log(line);
        if (skipping) pending = '';
        else if (pending.length > 8 * MIB) {
          client.#lost(new EventTooLarge('Pino line too long'));
          pending = '';
          skipping = true;
        }
        done();
      },
      final(done) {
        if (!skipping) log(pending + decoder.end());
        client.#wait().then(() => done(), () => done());
      }
    });
  }

  winston(options = {}) {
    const Transport = require('winston-transport');
    const client = this;
    return new class CairnTransport extends Transport {
      log(info, done) {
        // A transport error would end the application if nobody listens for it.
        try { logWinston((message, fields) => client.#add(message, fields), info); }
        catch (error) { client.#lost(error); }
        setImmediate(() => this.emit('logged', info));
        done();
      }
    }(options);
  }
}

module.exports = {Client};
