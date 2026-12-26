export interface BrowserLoggerOptions {
  endpoint: string;
  token: string;
  service: string;
  interval?: number;
  capacity?: number;
  /** A refused batch, or Cairn not answering for a while. Logs are kept and sent later in that case. */
  onError?: (error: unknown) => void;
}
export declare function createLogger(options: BrowserLoggerOptions): {
  log(message: string, options?: {level?: string; traceId?: string; fields?: Record<string, unknown>}): boolean;
  /** Rejects after four failed attempts in a row. The logs stay queued. */
  flush(): Promise<void>;
  /** Like flush, but gives up what could not be sent. */
  close(): Promise<void>;
};
