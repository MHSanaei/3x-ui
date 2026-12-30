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

const plain = new DBInbound({
  ...first,
  streamSettings: { network: 'tcp', security: 'none', tcpSettings: {} },
} as never);
const tlsInbound = (id: number) =>
  new DBInbound({
    ...first,
    id,
    streamSettings: {
      network: 'tcp',
      security: 'tls',
      tcpSettings: {},
      tlsSettings: {
        serverName: 'own.test',
        certificates: [{ certificateFile: '/own.pem', keyFile: '/own.key' }],
      },
    },
  } as never);
const tuicInbound = (id: number) =>
  new DBInbound({
    id,
    port: 42000 + id,
    listen: '',
    protocol: 'tuic',
    remark: `tuic-${id}`,
    enable: true,
    settings: { server: { sni: 'own.test', certificate: '/own.pem', private_key: '/own.key' } },
    streamSettings: {},
    sniffing: { enabled: false },
    nodeId: null,
  } as never);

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

const deferred = () =>
  new Promise<Msg>((resolve) => {
    reply = resolve as typeof reply;
  });

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockImplementation(async (url) => {
    if (url.endsWith('/realityWatch/status/1')) return watch(1, 'first', ['spare.test:443']);
    if (url.endsWith('/realityWatch/status/2')) return watch(2, 'second', []);
    if (/getNew(X25519Cert|mldsa65|VlessEnc)$/.test(url)) return deferred();
    return new Msg(true, '', url.endsWith('/fallbacks') ? [] : null);
  });
  vi.spyOn(HttpUtil, 'post').mockImplementation((url) =>
    /realityWatch\/switch|scanRealityTarget$|setting\/all$|getNewEchCert$|getCertHash$|update\/1$/.test(
      url,
    )
      ? deferred()
      : Promise.resolve(new Msg(true, '', null)),
  );
});

const settle = () => act(() => new Promise<void>((resolve) => setTimeout(resolve, 0)));
const saveButton = () => document.querySelector<HTMLElement>('.ant-modal-footer .ant-btn-primary')!;
const target = () => document.querySelector<HTMLInputElement>('input[value$=".test:443"]')?.value;

async function openForm(opened = first, tab = 'Security', onClose = () => {}) {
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
            onClose={onClose}
            onSaved={() => {}}
          />
        </ThemeProvider>
      </AntdRootConfig>
    </QueryClientProvider>
  );
  const { rerender } = render(ui(opened, true));
  const security = async () => {
    fireEvent.click(await screen.findByRole('tab', { name: tab }));
    await settle();
  };
  await security();
  return async (next: DBInbound) => {
    rerender(ui(opened, false));
    await settle();
    rerender(ui(next, true));
    await security();
  };
}

describe('a reply that arrives after its inbound dialog was closed', () => {
  it('does not put the switched target into another inbound', async () => {
    const reopen = await openForm();
    fireEvent.click(await screen.findByRole('button', { name: /Keep REALITY working/ }));
    fireEvent.click(await screen.findByRole('button', { name: 'Switch to this now' }));
    await reopen(second);
    expect(target()).toBe('second.test:443');

    await act(async () => reply(watch(1, 'spare', ['first.test:443'])));

    expect(target()).toBe('second.test:443');
  });

  // Its form was loaded before the switch, so saving it would put the old target back.
  it('still puts the switched target into the same inbound opened again', async () => {
    const reopen = await openForm();
    fireEvent.click(await screen.findByRole('button', { name: /Keep REALITY working/ }));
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

  it('does not put the keys generated on choosing REALITY into another inbound', async () => {
    const reopen = await openForm(plain);
    fireEvent.click(screen.getByRole('radio', { name: 'Reality' }));
    await reopen(second);

    await act(async () => reply(new Msg(true, '', { privateKey: 'late', publicKey: 'late' })));

    expect(screen.queryAllByDisplayValue('late')).toHaveLength(0);
    expect(screen.getByDisplayValue('key')).toBeTruthy();
  });

  it.each([
    [
      'Get New Cert',
      'Security',
      realityInbound,
      { privateKey: 'late-reply', publicKey: 'late-reply' },
    ],
    ['Get New Seed', 'Security', realityInbound, { seed: 'late-reply', verify: 'late-reply' }],
    [
      'Get New ECH Cert',
      'Security',
      tlsInbound,
      { echServerKeys: 'late-reply', echConfigList: 'late-reply' },
    ],
    [
      'Set Cert from Panel',
      'Security',
      tlsInbound,
      { webCertFile: 'late-reply', webKeyFile: 'late-reply' },
    ],
    ["Fill from this inbound's certificate", 'Security', tlsInbound, ['late-reply']],
    [
      'Generate',
      'Protocol',
      realityInbound,
      { auths: [{ id: 'x25519', decryption: 'late-reply', encryption: 'late-reply' }] },
    ],
  ])('does not put the reply to "%s" into another inbound', async (name, tab, inbound, obj) => {
    const late = () => document.body.innerHTML.includes('late-reply');
    const reopen = await openForm(inbound(1, 'first'), tab);
    const button = () => screen.getByRole('button', { name: new RegExp(`${name}$`) });
    fireEvent.click(button());
    await settle();
    await reopen(inbound(2, 'second'));
    const waiting = document.querySelectorAll('.ant-btn-loading').length;
    await act(async () => reply(new Msg(true, '', obj)));
    await settle();
    expect(late()).toBe(false);
    expect(waiting).toBe(0);

    fireEvent.click(button());
    await act(async () => reply(new Msg(true, '', obj)));
    await settle();
    expect(late()).toBe(true);
  });

  it('leaves the dialog of another inbound open when a slower save finishes', async () => {
    const onClose = vi.fn();
    const reopen = await openForm(first, 'Security', onClose);
    fireEvent.click(saveButton());
    await waitFor(() => expect(saveButton().className).toContain('ant-btn-loading'));
    await reopen(second);
    expect(saveButton().className).not.toContain('ant-btn-loading');

    await act(async () => reply(new Msg(true, '', { id: 1 })));
    await settle();
    expect(onClose).not.toHaveBeenCalled();

    fireEvent.click(saveButton());
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
  });

  it('does not put the panel certificate into another TUIC inbound', async () => {
    const certificate = new Msg(true, '', { webCertFile: '/late.pem', webKeyFile: '/late.key' });
    const reopen = await openForm(tuicInbound(1), 'Protocol');
    const load = () => screen.getByRole('button', { name: /Set Cert from Panel$/ });
    fireEvent.click(load());
    await settle();
    await reopen(tuicInbound(2));
    expect(load().className).not.toContain('ant-btn-loading');

    await act(async () => reply(certificate));
    await settle();
    expect(screen.queryAllByDisplayValue('/late.pem')).toHaveLength(0);

    fireEvent.click(load());
    await act(async () => reply(certificate));
    await waitFor(() => expect(screen.getByDisplayValue('/late.pem')).toBeTruthy());
  });
});

// A dead target takes the whole probe timeout, which is when the operator types another one.
it.each([
  ['Target', 'typed.test:443'],
  ['Xver', '2'],
])('drops the scan of a REALITY target whose %s was edited meanwhile', async (label, typed) => {
  await openForm();
  fireEvent.click(screen.getByRole('button', { name: /Scan$/ }));
  await settle();
  const edited = screen.getByLabelText<HTMLInputElement>(label);
  fireEvent.change(edited, { target: { value: typed } });
  await settle();
  const scanned = {
    target: 'scanned.test:443',
    serverNames: ['scanned.test'],
    certValid: true,
    reason: 'scan-verdict',
  };
  await act(async () => reply(new Msg(true, '', scanned)));
  await settle();

  expect(edited.value).toBe(typed);
  expect(document.body.innerHTML).not.toContain('scanned.test');
  expect(document.body.innerHTML).not.toContain('scan-verdict');
  expect(screen.getByRole('button', { name: /Scan$/ }).className).not.toContain('loading');
});

it('saves a Vision inbound without a seed after another one was open', async () => {
  const reopen = await openForm(first, 'Protocol');
  await reopen(second);
  fireEvent.click(saveButton());
  const saved = () => vi.mocked(HttpUtil.post).mock.calls.find(([url]) => /update\/2$/.test(url));
  await waitFor(() => expect(saved()).toBeDefined());
  const { settings } = saved()![1] as { settings: string };
  expect(JSON.parse(settings)).not.toHaveProperty('testseed');
});
