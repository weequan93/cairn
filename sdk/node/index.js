'use strict';

const {randomUUID} = require('node:crypto');
const {Writable} = require('node:stream');
const {StringDecoder} = require('node:string_decoder');
const {setTimeout: delay} = require('node:timers/promises');
const {isNativeError} = require('node:util/types');

const MIB = 1024 * 1024;
const pinoLevels = {10:'TRACE',20:'DEBUG',30:'INFO',40:'WARN',50:'ERROR',60:'FATAL'};
class EventTooLarge extends Error {}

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

function logWinston(client, info) {
  const {level, message, timestamp, trace_id, log_id, ...attributes} = info;
  const options = {level, timestamp, trace_id, log_id};
  // Prefer the stack, then the message alone. Only a size rejection
  // before enqueueing may fall back to a smaller representation.
  for (const includeStack of [true, false]) {
    const fields = winstonFields(info, attributes, includeStack);
    if (fields === attributes) break;
    try {
      return client.log(message, {...options, attributes:fields});
    } catch (error) {
      if (!(error instanceof EventTooLarge)) throw error;
    }
  }
  return client.log(message, {...options, attributes});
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
  #draining;
  #failure;
  #closed = false;
  #closing;

  constructor(service, {url = process.env.CAIRN_URL || 'http://127.0.0.1:4318',
                        token = process.env.CAIRN_WRITE_TOKEN, capacity = 2048,
                        interval = 500, allowHttp = false} = {}) {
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
    this.#target = endpoint.origin + '/ingest/ndjson';
    this.#service = service;
    this.#token = token;
    this.#capacity = capacity;
    this.#interval = interval;
  }

  log(message, {level = 'INFO', timestamp = new Date(), attributes = {},
                trace_id = '', log_id = Date.now() + '-' + randomUUID()} = {}) {
    if (this.#closed) throw new Error('Client closed');
    const event = {log_id, level, service: this.#service, trace_id,
      timestamp: new Date(timestamp).toISOString(), message: String(message), attributes};
    const raw = Buffer.from(JSON.stringify(event) + '\n');
    if (raw.length > 480 * 1024) throw new EventTooLarge('Event exceeds 480 KiB');
    if (this.#bytes + raw.length > 8 * MIB || this.#queue.length >= this.#capacity) {
      throw new Error('Cairn queue full');
    }
    this.#queue.push(raw);
    this.#bytes += raw.length;
    if (this.#queue.length >= 200 || this.#bytes >= MIB) {
      this.#start();
    } else if (!this.#timer && !this.#draining) {
      this.#timer = setTimeout(() => this.#start(), this.#interval);
      this.#timer.unref();
    }
    return log_id;
  }

  #start() {
    clearTimeout(this.#timer);
    this.#timer = undefined;
    if (this.#draining || !this.#queue.length) return;
    this.#draining = this.#drain().finally(() => {
      this.#draining = undefined;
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
      try {
        await this.#send(Buffer.concat(parts, size), parts.length);
      } catch (error) {
        this.#failure ??= error;
      }
    }
  }

  async #send(body, count) {
    let last;
    const key = randomUUID();
    for (let attempt = 0; attempt < 4; attempt++) {
      let response;
      let wait = 250 * 2 ** attempt;
      try {
        response = await fetch(this.#target, {
          method: 'POST', body, redirect: 'manual', signal: AbortSignal.timeout(10000),
          headers: {Authorization:'Bearer ' + this.#token, 'Content-Type':'application/x-ndjson', 'Idempotency-Key':key}
        });
      } catch (error) {
        last = error;
      }
      if (response) {
        if (response.status === 200) {
          // A transport can drop after headers even when the write committed.
          let ack;
          try { ack = await response.json(); }
          catch {
            last = new Error('Unreadable batch acknowledgement');
            if (attempt < 3) await delay(wait);
            continue;
          }
          if (ack.rejected || ack.accepted + ack.duplicates !== count) {
            throw new Error('Incomplete batch acknowledgement');
          }
          if (ack.truncated) throw new Error('Server truncated fields in accepted records');
          return;
        }
        await response.body?.cancel();
        last = new Error('Cairn returned HTTP ' + response.status);
        if (response.status !== 408 && response.status !== 429 && response.status < 500) throw last;
        const retry = Number(response.headers.get('Retry-After'));
        if (retry > 0) wait = 1000 * Math.min(30, retry);
      }
      if (attempt < 3) await delay(wait);
    }
    throw last;
  }

  async flush() {
    this.#start();
    while (this.#draining) await this.#draining;
    if (this.#failure) {
      const error = this.#failure;
      this.#failure = undefined;
      throw error;
    }
  }

  close() {
    this.#closed = true;
    this.#closing ??= this.flush();
    return this.#closing;
  }

  pino() {
    const client = this;
    const decoder = new StringDecoder('utf8');
    let pending = '';
    function log(line) {
      if (!line.trim()) return;
      const {level, time, msg, trace_id, log_id, ...attributes} = JSON.parse(line);
      client.log(msg ?? '', {level:pinoLevels[level] || level, timestamp:time, trace_id, log_id, attributes});
    }
    return new Writable({
      write(chunk, encoding, done) {
        try {
          const lines = (pending + decoder.write(chunk)).split('\n');
          pending = lines.pop();
          if (pending.length > 512 * 1024) throw new Error('Pino line too long');
          for (const line of lines) log(line);
          done();
        } catch (error) { done(error); }
      },
      final(done) {
        try { log(pending + decoder.end()); }
        catch (error) { done(error); return; }
        client.flush().then(() => done(), done);
      }
    });
  }

  winston(options = {}) {
    const Transport = require('winston-transport');
    const client = this;
    return new class CairnTransport extends Transport {
      log(info, done) {
        try {
          logWinston(client, info);
          setImmediate(() => this.emit('logged', info));
          done();
        } catch (error) { done(error); }
      }
    }(options);
  }
}

module.exports = {Client};
