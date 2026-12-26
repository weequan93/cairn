import type {Writable} from 'node:stream';

export interface Options {
  url?: string;
  token?: string;
  capacity?: number;
  interval?: number;
  allowHttp?: boolean;
  /** Called for each log or batch that was lost. */
  onError?: (error: Error) => void;
}
export interface Fields {
  level?: string;
  log_id?: string;
  trace_id?: string;
  timestamp?: string | Date | number;
  attributes?: Record<string, unknown>;
}
export class Client {
  constructor(service: string, options?: Options);
  /** Returns the log ID, or '' when the log could not be queued. */
  log(message: string, fields?: Fields): string;
  flush(): Promise<void>;
  close(): Promise<void>;
  pino(): Writable;
  winston(options?: Record<string, unknown>): Writable & { log(info: Record<string, unknown>, callback: (err?: Error) => void): void };
}
