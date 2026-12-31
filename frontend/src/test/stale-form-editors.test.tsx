import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { EditorView } from '@codemirror/view';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { DBInbound } from '@/models/dbinbound';
import InboundFormModal from '@/pages/inbounds/form/InboundFormModal';
import OutboundFormModal from '@/pages/xray/outbounds/OutboundFormModal';
import { HttpUtil } from '@/utils';

import { renderWithProviders } from './test-utils';

type Json = Record<string, unknown>;

const maskStream = (password: string): Json => ({
  network: 'kcp',
  security: 'none',
  kcpSettings: {},
  finalmask: { udp: [{ type: 'salamander', settings: { password } }] },
});
const sockoptStream = (value: string): Json => ({
  network: 'tcp',
  security: 'none',
  tcpSettings: { header: { type: 'none' } },
  sockopt: { mark: 255, customSockopt: [{ type: 'int', level: '6', opt: '19', value }] },
});
const templateStream = (name: string): Json => ({
  network: 'xdrive',
  security: 'none',
  xdriveSettings: {
    service: 'template',
    remoteFolder: 'folder',
    secrets: ['s'],
    template: { name },
  },
});

function openOutbound(streamSettings: Json) {
  const onConfirm = vi.fn();
  renderWithProviders(
    <OutboundFormModal
      open
      outbound={
        {
          protocol: 'vless',
          tag: 'edited',
          settings: {
            address: '192.0.2.1',
            port: 443,
            id: 'b831381d-6324-4d53-ad4f-8cda48b30811',
            encryption: 'none',
          },
          streamSettings,
        } as never
      }
      existingTags={[]}
      onClose={() => {}}
      onConfirm={onConfirm}
    />,
  );
  return onConfirm;
}

function openInbound(streamSettings: Json, sniffing: Json = { enabled: false }) {
  const dbInbound = new DBInbound({
    id: 7,
    port: 41234,
    listen: '',
    protocol: 'vless',
    remark: 'edited',
    enable: true,
    settings: { clients: [], decryption: 'none', encryption: 'none' },
    streamSettings,
    sniffing,
  } as never);
  renderWithProviders(
    <InboundFormModal
      open
      mode="edit"
      dbInbound={dbInbound}
      dbInbounds={[dbInbound]}
      availableNodes={[]}
      onClose={() => {}}
      onSaved={() => {}}
    />,
  );
}

const settle = () => act(async () => new Promise((resolve) => setTimeout(resolve, 80)));
const editorIn = (root: Element) =>
  EditorView.findFromDOM(root.querySelector<HTMLElement>('.cm-editor')!)!;
const replaceJson = (root: Element, change: (text: string) => string) => {
  const view = editorIn(root);
  const before = view.state.doc.toString();
  const after = change(before);
  expect(after).not.toBe(before);
  act(() => view.dispatch({ changes: { from: 0, to: before.length, insert: after } }));
};
// The Advanced tab nests tabs of its own that repeat the outer names after them.
const panel = (name: string) => screen.getAllByRole('tabpanel', { name, hidden: true })[0];
const openTab = (name: string) => fireEvent.click(screen.getAllByRole('tab', { name })[0]);

async function editOutboundJson(change: (text: string) => string) {
  openTab('JSON');
  await settle();
  replaceJson(panel('JSON'), change);
  openTab('Basics');
  await settle();
}

async function editInboundJson(change: (text: string) => string) {
  openTab('Advanced');
  await settle();
  replaceJson(panel('Advanced'), change);
  await settle();
  openTab('Stream');
  await settle();
}

function inboundJson() {
  openTab('Advanced');
  return JSON.parse(editorIn(panel('Advanced')).state.doc.toString()) as {
    streamSettings: Json;
    sniffing: Json;
  };
}

async function confirmed(onConfirm: ReturnType<typeof vi.fn>) {
  fireEvent.click(screen.getByRole('button', { name: /^(Save|Update|Confirm|Edit)/ }));
  await waitFor(() => expect(onConfirm).toHaveBeenCalledTimes(1));
  return (onConfirm.mock.calls[0][0] as { streamSettings: Json }).streamSettings;
}

const field = (label: string) => screen.getByLabelText<HTMLInputElement>(label);

beforeEach(() => {
  const ok = { success: true, msg: '', obj: null } as never;
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(ok);
  vi.spyOn(HttpUtil, 'post').mockResolvedValue(ok);
});

describe('outbound editors after a JSON tab edit', () => {
  it('shows and keeps the new mask', async () => {
    const onConfirm = openOutbound(maskStream('old'));
    await settle();
    await editOutboundJson((text) => text.replace('"old"', '"new"'));
    expect(field('Password').value).toBe('new');
    fireEvent.change(field('Password'), { target: { value: 'new1' } });
    await settle();
    expect((await confirmed(onConfirm)).finalmask).toEqual({
      udp: [{ type: 'salamander', settings: { password: 'new1' } }],
    });
  });

  it('shows and keeps the new custom sockopt', async () => {
    const onConfirm = openOutbound(sockoptStream('1111'));
    await settle();
    await editOutboundJson((text) => text.replace('"1111"', '"2222"'));
    expect(field('Value').value).toBe('2222');
    fireEvent.change(field('Opt'), { target: { value: '20' } });
    await settle();
    expect((await confirmed(onConfirm)).sockopt).toMatchObject({
      customSockopt: [{ level: '6', opt: '20', value: '2222' }],
    });
  });

  it('shows and keeps the new XDRIVE template', async () => {
    const onConfirm = openOutbound(templateStream('old'));
    await settle();
    await editOutboundJson((text) => text.replace('"old"', '"new"'));
    expect(editorIn(panel('Basics')).state.doc.toString()).toContain('"new"');
    act(() => editorIn(panel('Basics')).dispatch({ changes: { from: 1, insert: ' ' } }));
    expect((await confirmed(onConfirm)).xdriveSettings).toMatchObject({
      template: { name: 'new' },
    });
  });

  it('saves an old mask pasted in the JSON in the shape the form shows', async () => {
    const onConfirm = openOutbound(maskStream('old'));
    await settle();
    await editOutboundJson((text) => {
      const parsed = JSON.parse(text) as { streamSettings: Json };
      parsed.streamSettings.finalmask = {
        udp: [
          { type: 'xdns', settings: { domains: ['legacy.test'] } },
          { type: 'salamander', settings: { password: 'p', unknownKey: 1 } },
        ],
      };
      return JSON.stringify(parsed);
    });
    const { udp } = (await confirmed(onConfirm)).finalmask as { udp: Json[] };
    expect(udp[0].settings).toMatchObject({ domains: [{ names: ['legacy.test'] }] });
    expect(udp[1].settings).toEqual({ password: 'p', unknownKey: 1 });
  });

  it('empties the masks when the JSON drops them', async () => {
    openOutbound(maskStream('old'));
    await settle();
    await editOutboundJson((text) => {
      const parsed = JSON.parse(text) as { streamSettings: Json };
      delete parsed.streamSettings.finalmask;
      return JSON.stringify(parsed);
    });
    expect(screen.queryByLabelText('Password')).toBeNull();
  });
});

describe('inbound editors after an Advanced tab edit', () => {
  it('shows and keeps the new mask', async () => {
    openInbound(maskStream('old'));
    await settle();
    await editInboundJson((text) => text.replace('"old"', '"new"'));
    expect(field('Password').value).toBe('new');
    fireEvent.change(field('Password'), { target: { value: 'new1' } });
    await settle();
    expect(inboundJson().streamSettings.finalmask).toEqual({
      udp: [{ type: 'salamander', settings: { password: 'new1' } }],
    });
  });

  it('shows and keeps the new custom sockopt', async () => {
    openInbound(sockoptStream('1111'));
    await settle();
    await editInboundJson((text) => text.replace('"1111"', '"2222"'));
    expect(field('Value').value).toBe('2222');
    fireEvent.change(field('Opt'), { target: { value: '20' } });
    await settle();
    expect(inboundJson().streamSettings.sockopt).toMatchObject({
      customSockopt: [{ level: '6', opt: '20', value: '2222' }],
    });
  });

  it('shows and keeps the new XDRIVE template', async () => {
    openInbound(templateStream('old'));
    await settle();
    await editInboundJson((text) => text.replace('"old"', '"new"'));
    expect(editorIn(panel('Stream')).state.doc.toString()).toContain('"new"');
    act(() => editorIn(panel('Stream')).dispatch({ changes: { from: 1, insert: ' ' } }));
    await settle();
    expect(inboundJson().streamSettings.xdriveSettings).toMatchObject({
      template: { name: 'new' },
    });
  });

  it.each([
    ['masks', maskStream('old'), 'finalmask', 'Password'],
    ['custom sockopts', sockoptStream('1111'), 'sockopt.customSockopt', 'Value'],
  ])('empties the %s when the JSON drops them', async (_, stream, path, label) => {
    openInbound(stream);
    await settle();
    await editInboundJson((text) => {
      const parsed = JSON.parse(text) as { streamSettings: Json };
      const keys = path.split('.');
      const last = keys.pop()!;
      const owner = keys.reduce((node, key) => node[key] as Json, parsed.streamSettings);
      delete owner[last];
      return JSON.stringify(parsed);
    });
    expect(screen.queryByLabelText(label)).toBeNull();
  });

  it('keeps a mask as typed in the JSON, even one the form would rewrite', async () => {
    openInbound(maskStream('old'));
    await settle();
    const typed = {
      udp: [{ type: 'xdns', settings: { domains: ['legacy.test'], unknownKey: 1 } }],
    };
    await editInboundJson((text) => {
      const parsed = JSON.parse(text) as { streamSettings: Json };
      parsed.streamSettings.finalmask = typed;
      return JSON.stringify(parsed);
    });
    expect(inboundJson().streamSettings.finalmask).toEqual(typed);
  });

  it('drops a sniffing exclusion removed from the JSON', async () => {
    openInbound(maskStream('old'), {
      enabled: true,
      destOverride: ['http'],
      domainsExcluded: ['excluded.test'],
    });
    await settle();
    await editInboundJson((text) => {
      const parsed = JSON.parse(text) as { sniffing: Json };
      delete parsed.sniffing.domainsExcluded;
      return JSON.stringify(parsed);
    });
    openTab('Sniffing');
    expect(within(panel('Sniffing')).queryByText('excluded.test')).toBeNull();
    expect(inboundJson().sniffing).not.toHaveProperty('domainsExcluded');
  });

  it('keeps the sniffing choices while the JSON has it switched off', async () => {
    openInbound(maskStream('old'), {
      enabled: true,
      destOverride: ['http', 'tls'],
      domainsExcluded: ['excluded.test'],
    });
    await settle();
    openTab('Sniffing');
    await settle();
    const toggle = () => within(panel('Sniffing')).getAllByRole('switch', { hidden: true })[0];
    fireEvent.click(toggle());
    await settle();
    await editInboundJson((text) => text.replace('"old"', '"new"'));
    expect(inboundJson().sniffing).toEqual({ enabled: false });
    openTab('Sniffing');
    fireEvent.click(toggle());
    await settle();
    expect(inboundJson().sniffing).toEqual({
      enabled: true,
      destOverride: ['http', 'tls'],
      domainsExcluded: ['excluded.test'],
    });
  });

  it('keeps an exclusion the JSON removed gone after sniffing is switched off and on', async () => {
    openInbound(maskStream('old'), {
      enabled: true,
      destOverride: ['http'],
      domainsExcluded: ['excluded.test'],
    });
    await settle();
    await editInboundJson((text) => {
      const parsed = JSON.parse(text) as { sniffing: Json };
      delete parsed.sniffing.domainsExcluded;
      return JSON.stringify(parsed);
    });
    await editInboundJson((text) => {
      const parsed = JSON.parse(text) as { sniffing: Json };
      parsed.sniffing = { enabled: false };
      return JSON.stringify(parsed);
    });
    openTab('Sniffing');
    await settle();
    fireEvent.click(within(panel('Sniffing')).getAllByRole('switch', { hidden: true })[0]);
    await settle();
    expect(inboundJson().sniffing).toEqual({ enabled: true, destOverride: ['http'] });
  });

  it.each([
    ['in the form', false],
    ['in the JSON', true],
  ])('restores the sniffing choices when the JSON switches it back on, off %s', async (_, json) => {
    const sniffing = {
      enabled: true,
      destOverride: ['http'],
      domainsExcluded: ['excluded.test'],
    };
    openInbound(maskStream('old'), sniffing);
    await settle();
    const flip = (from: boolean) =>
      editInboundJson((text) => text.replace(`"enabled": ${from}`, `"enabled": ${!from}`));
    openTab('Sniffing');
    await settle();
    if (json) await flip(true);
    else fireEvent.click(within(panel('Sniffing')).getAllByRole('switch', { hidden: true })[0]);
    await settle();
    expect(inboundJson().sniffing).toEqual({ enabled: false });
    await flip(false);
    expect(inboundJson().sniffing).toEqual(sniffing);
    openTab('Sniffing');
    expect(within(panel('Sniffing')).queryByText('excluded.test')).not.toBeNull();
  });

  it('switches a new sniffing on from the JSON with the destinations it will store', async () => {
    openInbound(maskStream('old'));
    await settle();
    await editInboundJson((text) => text.replace('"enabled": false', '"enabled": true'));
    expect(inboundJson().sniffing).toEqual({
      enabled: true,
      destOverride: ['http', 'tls', 'quic', 'fakedns'],
    });
  });
});
