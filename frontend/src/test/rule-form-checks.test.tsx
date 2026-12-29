import { act, fireEvent, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import RuleFormModal, { type RoutingRule } from '@/pages/xray/routing/RuleFormModal';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

function openRule(rule: RoutingRule | null, takenRuleTags: string[] = []) {
  const onConfirm = vi.fn();
  renderWithProviders(
    <RuleFormModal
      open
      rule={rule}
      inboundTags={[]}
      outboundTags={['', 'direct']}
      balancerTags={[]}
      takenRuleTags={takenRuleTags}
      onClose={vi.fn()}
      onConfirm={onConfirm}
    />,
  );
  return onConfirm;
}

async function save() {
  await act(async () => {
    fireEvent.click(screen.getByRole('button', { name: /^(Save Changes|Create)$/ }));
  });
}

function type(label: string, value: string) {
  fireEvent.change(screen.getByRole('textbox', { name: label }), { target: { value } });
}

beforeEach(() => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
});
afterEach(() => vi.restoreAllMocks());

// The core refuses the whole config for one such rule, and the running core keeps the old one.
describe('RuleFormModal says why the core would refuse a rule', () => {
  it('asks for a target', async () => {
    const onConfirm = openRule(null);
    type('Port', '443');
    await save();
    expect(screen.getByText('Pick an outbound tag or a balancer tag')).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it('asks for a condition', async () => {
    const onConfirm = openRule({ type: 'field', outboundTag: 'direct' });
    await save();
    expect(screen.getByText(/^Add at least one condition/)).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it.each([
    ['Port', 'abc'],
    ['Source port', '70000'],
    ['Local port', '1000-'],
    ['VLESS route', '010'],
  ])('refuses %s %s', async (label, value) => {
    const onConfirm = openRule({ type: 'field', user: ['a@test'], outboundTag: 'direct' });
    type(label, value);
    await save();
    expect(screen.getByText(/^Use ports and ranges/)).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it('takes every port form the core takes', async () => {
    const onConfirm = openRule({ type: 'field', outboundTag: 'direct' });
    type('Port', '0, 53,1000-2000,env:PORTS');
    await save();
    expect(onConfirm).toHaveBeenCalledWith(
      expect.objectContaining({ port: '0, 53,1000-2000,env:PORTS' }),
    );
  });

  it('shows what Go says about an attribute pattern', async () => {
    const post = vi
      .spyOn(HttpUtil, 'post')
      .mockResolvedValue(new Msg(false, 'error parsing regexp: missing closing )'));
    const onConfirm = openRule({
      type: 'field',
      attrs: { ':path': '(' },
      outboundTag: 'direct',
    });
    await save();
    expect(post).toHaveBeenCalledWith(
      '/panel/api/setting/validateRegex',
      { regex: '(' },
      { silent: true },
    );
    expect(screen.getByText('error parsing regexp: missing closing )')).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it('names a stored value the form cannot read instead of doing nothing', async () => {
    const rule = { type: 'field', attrs: { ':method': 5 }, outboundTag: 'direct' };
    const onConfirm = openRule(rule as unknown as RoutingRule);
    await save();
    expect(screen.getByText(/^attrs\.0\.1: /)).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it('stores an unfinished rule that is switched off, as the core never reads it', async () => {
    const onConfirm = openRule({ type: 'field', enabled: false, comment: 'later' });
    await save();
    expect(onConfirm).toHaveBeenCalledWith({ type: 'field', enabled: false, comment: 'later' });
  });
});

describe('RuleFormModal rule tag', () => {
  it.each([
    ['guest', 'Another rule already uses this tag'],
    ['xui-dns-allow-5353', 'The panel uses this tag for its own DNS rules'],
  ])('refuses %s', async (tag, message) => {
    const onConfirm = openRule({ type: 'field', port: 53, outboundTag: 'direct' }, ['guest']);
    type('Rule tag', tag);
    await save();
    expect(screen.getByText(message)).toBeTruthy();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it('leaves the tag of a rule the panel manages in place', async () => {
    const managed = {
      type: 'field',
      ruleTag: 'xui-dns-allow',
      ip: ['10.0.0.1'],
      port: '53',
      outboundTag: 'direct',
    };
    const onConfirm = openRule(managed);
    await save();
    expect(onConfirm).toHaveBeenCalledWith(expect.objectContaining(managed));
  });
});

describe('RuleFormModal local and process conditions', () => {
  it('shows and saves them in the shapes the core reads', async () => {
    const onConfirm = openRule({
      type: 'field',
      localIP: ['10.0.0.1'],
      localPort: 8443,
      process: 'curl,self/',
      localOS: ['linux'],
      outboundTag: 'direct',
    });
    expect(screen.getByText('self/')).toBeTruthy();
    type('Local IPs', '10.0.0.0/8, 192.168.1.1');
    type('Local port', '443,8443');
    await save();
    expect(onConfirm).toHaveBeenCalledWith(
      expect.objectContaining({
        localIP: ['10.0.0.0/8', '192.168.1.1'],
        localPort: '443,8443',
        process: ['curl', 'self/'],
        localOS: ['linux'],
      }),
    );
  });
});

describe('RuleFormModal webhook', () => {
  const base = { type: 'field', port: '443', outboundTag: 'direct' };

  // The core checks nothing: a bad URL costs one failed request per connection.
  it.each(['example.com/hook', 'ftp://example.com', 'http://', 'hook'])(
    'refuses %s',
    async (url) => {
      const onConfirm = openRule(base);
      type('Webhook URL', url);
      await save();
      expect(screen.getByText(/^Use an http:\/\/ or https:\/\/ address/)).toBeTruthy();
      expect(onConfirm).not.toHaveBeenCalled();
    },
  );

  it.each(['https://example.com/hook?k=1', '/run/hook.sock:/events', '@hook'])(
    'takes %s',
    async (url) => {
      const onConfirm = openRule(base);
      type('Webhook URL', url);
      await save();
      expect(onConfirm.mock.calls[0][0].webhook).toEqual({ url });
    },
  );

  it('keeps the headers, the interval and keys it has no field for', async () => {
    const webhook = {
      url: 'https://example.com/hook',
      deduplication: 60,
      headers: { Authorization: 'Bearer x' },
      future: true,
    };
    const onConfirm = openRule({ ...base, webhook });
    await save();
    expect(onConfirm.mock.calls[0][0].webhook).toEqual(webhook);
  });

  it('is removed when the URL is cleared', async () => {
    const onConfirm = openRule({ ...base, webhook: { url: 'https://example.com/hook' } });
    type('Webhook URL', '');
    await save();
    expect(onConfirm.mock.calls[0][0]).not.toHaveProperty('webhook');
  });
});

// The pattern check asks the panel, and until it answers the dialog is still on screen.
describe('RuleFormModal while an attribute pattern is being checked', () => {
  it('adds the rule once when confirm is pressed twice', async () => {
    const answers: ((msg: Msg<unknown>) => void)[] = [];
    vi.spyOn(HttpUtil, 'post').mockImplementation(
      () => new Promise((resolve) => answers.push(resolve)),
    );
    const onConfirm = openRule({
      type: 'field',
      attrs: { ':path': '^/api' },
      outboundTag: 'direct',
    });
    const confirm = document.querySelector('.ant-modal-footer .ant-btn-primary') as HTMLElement;
    await act(async () => fireEvent.click(confirm));
    await act(async () => fireEvent.click(confirm));
    await act(async () => answers.forEach((answer) => answer(new Msg(true, ''))));
    expect(onConfirm).toHaveBeenCalledTimes(1);
  });
});

describe('RuleFormModal attribute rows', () => {
  const blankRows = () =>
    [...document.querySelectorAll('.ant-form-item')].filter(
      (item) => !item.textContent && !item.querySelector('input, button'),
    );

  it('takes no row in the form until an attribute is added', () => {
    openRule(null);
    expect(blankRows()).toEqual([]);

    const attributes = screen.getByText('Attributes').closest('.ant-form-item') as HTMLElement;
    fireEvent.click(within(attributes).getByRole('button', { name: 'Add' }));
    fireEvent.change(screen.getByPlaceholderText('Value'), { target: { value: '^/api' } });
    expect(screen.getByDisplayValue('^/api')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Remove' }));
    expect(blankRows()).toEqual([]);
  });
});
