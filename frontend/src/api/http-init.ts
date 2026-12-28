const SAFE_METHODS = new Set(['GET', 'HEAD', 'OPTIONS', 'TRACE']);
const CSRF_TOKEN_PATH = '/csrf-token';

let csrfToken: string | null = null;
let csrfFetchPromise: Promise<string | null> | null = null;
let metaTokenStale = false;
let sessionExpired = false;
let basePathPrefix = '';

export interface HttpResponse {
  ok: boolean;
  status: number;
  statusText: string;
  data: unknown;
}

export class HttpError extends Error {
  status: number;
  response: { status: number; statusText: string; data: unknown };

  constructor(status: number, statusText: string, data: unknown) {
    super(`Request failed with status ${status}`);
    this.name = 'HttpError';
    this.status = status;
    this.response = { status, statusText, data };
  }
}

// The request never got an answer: the panel was unreachable or the timeout passed. fetch
// words this differently in every browser, so callers show their own message instead.
export class NetworkError extends Error {
  constructor(cause: unknown) {
    super('The panel could not be reached', { cause });
    this.name = 'NetworkError';
  }
}

export interface HttpRequestOptions {
  headers?: Record<string, string> | Headers;
  params?: unknown;
  timeout?: number;
  signal?: AbortSignal;
  retryCsrf?: boolean;
}

function readMetaToken(): string | null {
  return document.querySelector('meta[name="csrf-token"]')?.getAttribute('content') || null;
}

function updateMetaToken(token: string): void {
  const meta = document.querySelector('meta[name="csrf-token"]');
  if (meta && typeof meta.setAttribute === 'function') meta.setAttribute('content', token);
}

async function fetchCsrfToken(): Promise<string | null> {
  try {
    const res = await fetch(basePathPrefix + CSRF_TOKEN_PATH, {
      method: 'GET',
      credentials: 'same-origin',
      headers: { 'X-Requested-With': 'XMLHttpRequest' },
    });
    if (!res.ok) return null;
    const json = (await res.json()) as { success?: boolean; obj?: unknown } | null;
    return json?.success && typeof json.obj === 'string' ? json.obj : null;
  } catch {
    return null;
  }
}

async function coalesceCsrfFetch(): Promise<string | null> {
  if (!csrfFetchPromise) {
    csrfFetchPromise = fetchCsrfToken().finally(() => {
      csrfFetchPromise = null;
    });
  }
  const fetched = await csrfFetchPromise;
  if (fetched) {
    csrfToken = fetched;
    metaTokenStale = false;
    updateMetaToken(fetched);
  }
  return fetched;
}

async function ensureCsrfToken(): Promise<string | null> {
  if (csrfFetchPromise) {
    const fetched = await csrfFetchPromise;
    return fetched ?? csrfToken;
  }
  if (csrfToken) return csrfToken;
  if (!metaTokenStale) {
    const meta = readMetaToken();
    if (meta) {
      csrfToken = meta;
      return csrfToken;
    }
  }
  return coalesceCsrfFetch();
}

async function refreshCsrfToken(rejectedToken: string | null): Promise<string | null> {
  if (csrfFetchPromise) {
    return csrfFetchPromise;
  }
  if (csrfToken && rejectedToken && csrfToken !== rejectedToken) {
    return csrfToken;
  }
  csrfToken = null;
  metaTokenStale = true;
  return coalesceCsrfFetch();
}

function encodeForm(data: unknown): string {
  if (data == null || typeof data !== 'object') return '';
  const parts: string[] = [];
  const append = (key: string, value: unknown): void => {
    if (value === undefined) return;
    if (value === null) {
      parts.push(`${encodeURIComponent(key)}=`);
      return;
    }
    if (Array.isArray(value)) {
      value.forEach((item) => append(key, item));
      return;
    }
    if (typeof value === 'object') {
      Object.entries(value as Record<string, unknown>).forEach(([k, v]) =>
        append(`${key}[${k}]`, v),
      );
      return;
    }
    parts.push(`${encodeURIComponent(key)}=${encodeURIComponent(String(value))}`);
  };
  Object.entries(data as Record<string, unknown>).forEach(([k, v]) => append(k, v));
  return parts.join('&');
}

function appendQuery(url: string, query: string): string {
  if (query === '') return url;
  const hashIndex = url.indexOf('#');
  const path = hashIndex === -1 ? url : url.slice(0, hashIndex);
  const hash = hashIndex === -1 ? '' : url.slice(hashIndex);
  const hasQuery = path.includes('?');
  const separator = !hasQuery ? '?' : path.endsWith('?') || path.endsWith('&') ? '' : '&';
  return `${path}${separator}${query}${hash}`;
}

function requestSignal(options: HttpRequestOptions): AbortSignal | undefined {
  if (!options.timeout) return options.signal;
  const timeout = AbortSignal.timeout(options.timeout);
  if (!options.signal) return timeout;
  if (typeof AbortSignal.any === 'function') return AbortSignal.any([options.signal, timeout]);
  const controller = new AbortController();
  // Keep the reason, so a timeout still reads as a TimeoutError.
  const follow = (source: AbortSignal) => () => controller.abort(source.reason);
  options.signal.addEventListener('abort', follow(options.signal), { once: true });
  timeout.addEventListener('abort', follow(timeout), { once: true });
  return controller.signal;
}

async function performFetch(
  method: string,
  url: string,
  data: unknown,
  options: HttpRequestOptions,
  csrfOverride?: string | null,
): Promise<Response> {
  const upper = method.toUpperCase();
  const headers = new Headers(options.headers);
  headers.set('X-Requested-With', 'XMLHttpRequest');

  let body: BodyInit | undefined;
  if (data instanceof FormData) {
    body = data;
    headers.delete('Content-Type');
  } else if (!SAFE_METHODS.has(upper)) {
    const declaredType = (headers.get('Content-Type') || '').toLowerCase();
    if (declaredType.startsWith('application/json')) {
      if (data !== undefined) {
        body = typeof data === 'string' ? data : JSON.stringify(data);
      }
    } else {
      headers.set('Content-Type', 'application/x-www-form-urlencoded; charset=UTF-8');
      body = encodeForm(data);
    }
  }

  if (!SAFE_METHODS.has(upper)) {
    const token = csrfOverride !== undefined ? csrfOverride : await ensureCsrfToken();
    if (token) headers.set('X-CSRF-Token', token);
  }

  const query = encodeForm(options.params);
  const fullUrl = basePathPrefix + appendQuery(url, query);
  const signal = requestSignal(options);

  try {
    return await fetch(fullUrl, {
      method: upper,
      headers,
      body,
      credentials: 'same-origin',
      signal,
    });
  } catch (error) {
    throw asNetworkError(error);
  }
}

// A caller's own abort stays an AbortError; only a failed or timed-out request is wrapped.
function asNetworkError(error: unknown): unknown {
  const timedOut = error instanceof DOMException && error.name === 'TimeoutError';
  return error instanceof TypeError || timedOut ? new NetworkError(error) : error;
}

async function parseBody(res: Response): Promise<unknown> {
  if (res.status === 204 || res.status === 205) return '';
  // The body can still time out or drop after the headers arrived.
  const text = await res.text().catch((error: unknown) => {
    throw asNetworkError(error);
  });
  if (text === '') return '';
  const contentType = (res.headers.get('content-type') || '').toLowerCase();
  if (contentType.includes('application/json') || text[0] === '{' || text[0] === '[') {
    try {
      return JSON.parse(text);
    } catch {
      return text;
    }
  }
  return text;
}

export async function httpRequest(
  method: string,
  url: string,
  data?: unknown,
  options: HttpRequestOptions = {},
): Promise<HttpResponse> {
  const upper = method.toUpperCase();
  let sentToken: string | null = null;
  if (!SAFE_METHODS.has(upper)) {
    sentToken = await ensureCsrfToken();
  }
  let res = await performFetch(method, url, data, options, sentToken);

  if (res.status === 403 && !SAFE_METHODS.has(upper) && options.retryCsrf !== false) {
    const fresh = await refreshCsrfToken(sentToken);
    if (fresh) {
      res = await performFetch(method, url, data, options, fresh);
    }
  }

  if (res.status === 401) {
    if (!sessionExpired) {
      sessionExpired = true;
      // The panel serves the login page at this URL, so the login returns here.
      window.location.reload();
    }
    return new Promise<HttpResponse>(() => {});
  }

  const parsed = await parseBody(res);
  if (!res.ok) throw new HttpError(res.status, res.statusText, parsed);
  return { ok: true, status: res.status, statusText: res.statusText, data: parsed };
}

export function withBasePath(path: string): string {
  return basePathPrefix + path;
}

export function setupHttp(): void {
  let basePath: string | null | undefined = window.X_UI_BASE_PATH;
  if (!basePath) {
    const metaTag = document.querySelector('meta[name="base-path"]');
    basePath = metaTag ? metaTag.getAttribute('content') : null;
  }
  basePathPrefix =
    typeof basePath === 'string' && basePath !== '' && basePath !== '/'
      ? basePath.replace(/\/$/, '')
      : '';

  csrfToken = readMetaToken();
  metaTokenStale = false;
  csrfFetchPromise = null;
}
