import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { ThemeProvider } from '@/hooks/useTheme';
import { AntdRootConfig } from '@/i18n/AntdRootConfig';
import { DBInbound } from '@/models/dbinbound';
import InboundFormModal from '@/pages/inbounds/form/InboundFormModal';
import { HttpUtil, Msg } from '@/utils';

import { makeTestQueryClient } from './test-utils';

const realityInbound = (id: number, name: string) =>
  new DBInbound({
    id,
    port: 41000 + id,
    listen: '',
    protocol: 'vless',
    remark: name,
    enable: true,
    settings: { clients: [], decryption: 'none', encryption: 'none' },
    streamSettings: {
      network: 'tcp',
      security: 'reality',
      tcpSettings: { header: { type: 'none' } },
      realitySettings: {
        target: `${name}.test:443`,
        serverNames: [`${name}.test`],
        privateKey: 'key',
        shortIds: ['ab'],
        settings: { publicKey: 'pub', fingerprint: 'chrome', spiderX: '/' },
      },
    },
    sniffing: { enabled: false },
    nodeId: null,
  } as never);

const first = realityInbound(1, 'first');
const second = realityInbound(2, 'second');

const watch = (id: number, target: string, spares: string[]) =>
  new Msg(true, '', {
    inboundId: id,
    target: `${target}.test:443`,
    serverNames: [`${target}.test`],
    spares,
    auto: false,
    checkedAt: 0,
    ok: false,
    fails: 0,
    reason: '',
    latencyMs: 0,
    events: [],
  });

let reply: (msg: unknown) => void;

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.endsWith('/realityWatch/status/1')) return watch(1, 'first', ['spare.test:443']);
    if (url.endsWith('/realityWatch/status/2')) return watch(2, 'second', []);
    return new Msg(true, '', null);
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation((url) =>
    /realityWatch\/switch|scanRealityTarget$/.test(url)
      ? new Promise((resolve) => {
          reply = resolve as typeof reply;
        })
      : Promise.resolve(new Msg(true, '', null)),
  );
});

const settle = () => act(() => new Promise<void>((resolve) => setTimeout(resolve, 0)));
const target = () => document.querySelector<HTMLInputElement>('input[value$=".test:443"]')?.value;

async function openForm() {
  const queryClient = makeTestQueryClient();
  const ui = (dbInbound: DBInbound, open: boolean) => (
    <QueryClientProvider client={queryClient}>
      <AntdRootConfig>
        <ThemeProvider>
          <InboundFormModal
            open={open}
            mode="edit"
            dbInbound={dbInbound}
            dbInbounds={[first, second]}
            availableNodes={[]}
            onClose={() => {}}
            onSaved={() => {}}
          />
        </ThemeProvider>
      </AntdRootConfig>
    </QueryClientProvider>
  );
  const { rerender } = render(ui(first, true));
  const security = async () => {
    fireEvent.click(await screen.findByRole('tab', { name: 'Security' }));
    await settle();
  };
  await security();
  return async (next: DBInbound) => {
    rerender(ui(first, false));
    await settle();
    rerender(ui(next, true));
    await security();
  };
}

describe('a REALITY reply that arrives after its dialog was closed', () => {
  it('does not put the switched target into another inbound', async () => {
    const reopen = await openForm();
    fireEvent.click(await screen.findByRole('button', { name: 'Switch to this now' }));
    await reopen(second);
    expect(target()).toBe('second.test:443');

    await act(async () => reply(watch(1, 'spare', ['first.test:443'])));

    expect(target()).toBe('second.test:443');
  });

  // Its form was loaded before the switch, so saving it would put the old target back.
  it('still puts the switched target into the same inbound opened again', async () => {
    const reopen = await openForm();
    fireEvent.click(await screen.findByRole('button', { name: 'Switch to this now' }));
    await reopen(first);
    expect(target()).toBe('first.test:443');

    await act(async () => reply(watch(1, 'spare', ['first.test:443'])));

    await waitFor(() => expect(target()).toBe('spare.test:443'));
  });

  it('does not put a scanned target into another inbound', async () => {
    const reopen = await openForm();
    const scanButton = () => screen.getByRole('button', { name: /Scan$/ });
    fireEvent.click(scanButton());
    await settle();
    expect(scanButton().className).toContain('ant-btn-loading');
    await reopen(second);
    expect(target()).toBe('second.test:443');
    expect(scanButton().className).not.toContain('ant-btn-loading');

    await act(async () =>
      reply(
        new Msg(true, '', {
          target: 'first.test:443',
          serverNames: ['first.test'],
          feasible: true,
          certValid: true,
        }),
      ),
    );

    expect(target()).toBe('second.test:443');
  });
});
