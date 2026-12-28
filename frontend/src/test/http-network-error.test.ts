import { afterEach, beforeAll, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { delay, http, HttpResponse } from 'msw';
import i18next from 'i18next';

import { setupHttp } from '@/api/http-init';
import { HttpUtil } from '@/utils';
import enUS from '../../../internal/web/translation/en-US.json';

import { CSRF_TOKEN } from './msw/handlers';
import { server } from './msw/server';

const toast = vi.hoisted(() => ({
  success: vi.fn(),
  error: vi.fn(),
  warning: vi.fn(),
  info: vi.fn(),
  loading: vi.fn(),
}));

vi.mock('@/utils/messageBus', () => ({
  getMessage: () => toast,
}));

const ORIGIN = 'http://localhost';
const NO_RESPONSE = enUS.panelNoResponse;

// fetch rejects with a browser-specific TypeError ("Failed to fetch", "Load failed", ...)
// when the panel does not answer; the panel shows its own message instead.
describe('HttpUtil when the panel does not answer', () => {
  beforeAll(async () => {
    if (!i18next.isInitialized) {
      await i18next.init({
        lng: 'en-US',
        resources: { 'en-US': { translation: enUS } },
      });
    }
  });

  beforeEach(() => {
    vi.clearAllMocks();
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
    vi.stubGlobal('document', { querySelector: () => null });
    window.X_UI_BASE_PATH = ORIGIN;
    setupHttp();
    server.use(
      http.get(`${ORIGIN}/csrf-token`, () => HttpResponse.json({ success: true, obj: CSRF_TOKEN })),
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    delete window.X_UI_BASE_PATH;
  });

  it('reports a dropped connection with its own message, not the browser text', async () => {
    server.use(
      http.post(`${ORIGIN}/panel/api/test`, () => HttpResponse.error()),
      http.get(`${ORIGIN}/panel/api/test`, () => HttpResponse.error()),
    );

    const post = await HttpUtil.post('/panel/api/test', { a: 1 });
    const get = await HttpUtil.get('/panel/api/test');

    expect(post).toMatchObject({ success: false, msg: NO_RESPONSE });
    expect(get).toMatchObject({ success: false, msg: NO_RESPONSE });
    expect(toast.error).toHaveBeenCalledWith(NO_RESPONSE);
  });

  it('reports a request that timed out the same way', async () => {
    server.use(
      http.post(`${ORIGIN}/panel/api/test`, async () => {
        await delay(500);
        return HttpResponse.json({ success: true });
      }),
    );

    const msg = await HttpUtil.post('/panel/api/test', undefined, { timeout: 20, silent: true });

    expect(msg).toMatchObject({ success: false, msg: NO_RESPONSE });
  });

  // MSW cannot cut a body short without tripping undici, so fetch hands back the broken body.
  it.each([
    ['a timeout', new DOMException('The operation was aborted due to timeout', 'TimeoutError')],
    ['a dropped connection', new TypeError('terminated')],
  ])('reports %s while the body is still arriving the same way', async (_, failure) => {
    const body = new ReadableStream({
      start(controller) {
        controller.enqueue(new TextEncoder().encode('{"success":'));
        controller.error(failure);
      },
    });
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(body, { headers: { 'Content-Type': 'application/json' } })),
    );

    const msg = await HttpUtil.get('/panel/api/test', undefined, { silent: true });

    expect(msg).toMatchObject({ success: false, msg: NO_RESPONSE });
  });

  it('recognises the timeout without AbortSignal.any too', async () => {
    const any = Object.getOwnPropertyDescriptor(AbortSignal, 'any');
    Object.defineProperty(AbortSignal, 'any', { value: undefined, configurable: true });
    onTestFinished(() => {
      if (any) Object.defineProperty(AbortSignal, 'any', any);
    });
    server.use(
      http.post(`${ORIGIN}/panel/api/test`, async () => {
        await delay(500);
        return HttpResponse.json({ success: true });
      }),
    );

    const msg = await HttpUtil.post('/panel/api/test', undefined, {
      timeout: 20,
      signal: new AbortController().signal,
      silent: true,
    });

    expect(msg).toMatchObject({ success: false, msg: NO_RESPONSE });
  });

  it('does not report a request its caller aborted as an unanswered one', async () => {
    server.use(
      http.post(`${ORIGIN}/panel/api/test`, async () => {
        await delay(500);
        return HttpResponse.json({ success: true });
      }),
    );
    const request = new AbortController();

    const pending = HttpUtil.post('/panel/api/test', undefined, {
      signal: request.signal,
      silent: true,
    });
    request.abort();
    const msg = await pending;

    expect(msg.success).toBe(false);
    expect(msg.msg).not.toBe(NO_RESPONSE);
  });
});
