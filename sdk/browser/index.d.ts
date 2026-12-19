export interface BrowserLoggerOptions {
  endpoint: string;
  token: string;
  service: string;
  interval?: number;
  capacity?: number;
  onError?: (error: unknown) => void;
}
export declare function createLogger(options: BrowserLoggerOptions): {
  log(message: string, options?: {level?: string; traceId?: string; fields?: Record<string, unknown>}): boolean;
  flush(): Promise<void>;
  close(): Promise<void>;
};
