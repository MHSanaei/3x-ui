import { afterEach, describe, it, expect, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import RuleFormModal from '@/pages/xray/routing/RuleFormModal';
import { toMatcherEntries } from '@/pages/xray/routing/helpers';
import { HttpUtil, Msg } from '@/utils';

import { renderWithProviders } from './test-utils';

function mockUserSuggestions(...emails: string[]) {
  return vi
    .spyOn(HttpUtil, 'get')
    .mockImplementation(
      async (path) =>
        new Msg(true, '', path === '/panel/api/clients/userSuggestions' ? { emails } : []),
    );
}

function pickOutbound(tag: string) {
  fireEvent.mouseDown(screen.getByRole('combobox', { name: 'Outbound tag' }));
  fireEvent.click(screen.getByText(tag, { selector: '.ant-select-item-option-content' }));
}

describe('RuleFormModal edit preserves unsurfaced fields', () => {
  afterEach(() => vi.restoreAllMocks());

  it('keeps a field the form does not surface (ruleTag) when saving an edit', () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
    const onConfirm = vi.fn();
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    renderWithProviders(
      <QueryClientProvider client={queryClient}>
        <RuleFormModal
          open
          rule={{
            type: 'field',
            port: '443',
            outboundTag: 'block',
            ruleTag: 'my-tag',
            enabled: true,
          }}
          inboundTags={[]}
          outboundTags={['block']}
          balancerTags={[]}
          onClose={vi.fn()}
          onConfirm={onConfirm}
        />
      </QueryClientProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0]).toMatchObject({ ruleTag: 'my-tag' });
  });

  it('selects existing clients for the user criterion', async () => {
    const get = mockUserSuggestions('alice@example.com', 'bob@example.com');
    const onConfirm = vi.fn();
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    renderWithProviders(
      <RuleFormModal
        open
        rule={null}
        inboundTags={[]}
        outboundTags={['direct']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
      { queryClient },
    );

    const userField = screen.getByRole('combobox', { name: 'User' });
    expect(screen.getByText('Select users')).toBeTruthy();
    fireEvent.mouseDown(userField);
    for (const email of ['alice@example.com', 'bob@example.com']) {
      fireEvent.click(
        await screen.findByText(email, { selector: '.ant-select-item-option-content' }),
      );
    }
    expect(get).toHaveBeenCalledWith(
      '/panel/api/clients/userSuggestions',
      { search: '' },
      expect.objectContaining({ silent: true }),
    );
    pickOutbound('direct');
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    expect(onConfirm).toHaveBeenCalledWith(
      expect.objectContaining({ user: ['alice@example.com', 'bob@example.com'] }),
    );
  });

  it('preserves a saved user that is no longer in the client list', async () => {
    mockUserSuggestions('alice@example.com');
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{ type: 'field', user: ['removed@example.com'], outboundTag: 'direct' }}
        inboundTags={[]}
        outboundTags={['direct']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    await waitFor(() => expect(screen.getByText('removed@example.com')).toBeTruthy());
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledWith(
      expect.objectContaining({ user: ['removed@example.com'] }),
    );
  });

  it('accepts a custom user identifier that is not a client record', async () => {
    mockUserSuggestions('alice@example.com');
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={null}
        inboundTags={[]}
        outboundTags={['direct']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const userField = screen.getByLabelText('User');
    fireEvent.change(userField, { target: { value: 'office-proxy,' } });
    pickOutbound('direct');
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    expect(onConfirm).toHaveBeenCalledWith(expect.objectContaining({ user: ['office-proxy'] }));
  });

  it('loads legacy source alias into Source IP and canonicalizes on save', () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{ type: 'field', ip: ['geoip:cn'], source: ['::0/0'], outboundTag: 'v6-out' }}
        inboundTags={[]}
        outboundTags={['v6-out', 'direct']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const sourceIpInput = screen.getAllByPlaceholderText(
      '0.0.0.0/8, fc00::/7, geoip:ir',
    )[0] as HTMLInputElement;
    expect(sourceIpInput.value).toBe('::0/0');

    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const saved = onConfirm.mock.calls[0][0];
    expect(saved).toMatchObject({ sourceIP: ['::0/0'], outboundTag: 'v6-out' });
    expect(saved).not.toHaveProperty('source');
  });

  it('clears legacy source alias when Source IP input is emptied', () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{ type: 'field', source: ['::0/0'], port: '443', outboundTag: 'v6-out' }}
        inboundTags={[]}
        outboundTags={['v6-out']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const sourceIpInput = screen.getAllByPlaceholderText('0.0.0.0/8, fc00::/7, geoip:ir')[0];
    fireEvent.change(sourceIpInput, { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const saved = onConfirm.mock.calls[0][0];
    expect(saved).not.toHaveProperty('sourceIP');
    expect(saved).not.toHaveProperty('source');
  });

  it('prefers domains over domain when both are present (matching Xray router.go)', () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domain: ['full:first.example'],
          domains: ['full:second.example'],
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const saved = onConfirm.mock.calls[0][0];
    expect(saved.domain).toEqual(['full:second.example']);
    expect(saved).not.toHaveProperty('domains');
  });

  it('preserves reporter source and ip restriction when changing only outboundTag', () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          ip: ['geoip:cn'],
          source: ['::0/0'],
          outboundTag: 'v6-out',
        }}
        inboundTags={[]}
        outboundTags={['v6-out', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const sourceIpInput = screen.getAllByPlaceholderText(
      '0.0.0.0/8, fc00::/7, geoip:ir',
    )[0] as HTMLInputElement;
    expect(sourceIpInput.value).toBe('::0/0');

    const selects = screen.getAllByRole('combobox');
    const outboundSelect = selects[selects.length - 2];
    fireEvent.mouseDown(outboundSelect);
    fireEvent.click(screen.getByText('proxy', { selector: '.ant-select-item-option-content' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const saved = onConfirm.mock.calls[0][0];
    expect(saved).toMatchObject({
      ip: ['geoip:cn'],
      sourceIP: ['::0/0'],
      outboundTag: 'proxy',
    });
    expect(saved).not.toHaveProperty('source');
  });

  it('prefers sourceIP over source, keeps sourceIP-only and equal aliases, and preserves unknown matchers', () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          source: ['10.0.0.1'],
          sourceIP: ['192.168.1.0/24'],
          domain: ['same.example'],
          domains: ['same.example'],
          domainMatcher: 'mph',
          futureMatcher: { mode: 'strict' },
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const saved = onConfirm.mock.calls[0][0];
    expect(saved).toMatchObject({
      sourceIP: ['192.168.1.0/24'],
      domain: ['same.example'],
      domainMatcher: 'mph',
      futureMatcher: { mode: 'strict' },
    });
    expect(saved).not.toHaveProperty('source');
    expect(saved).not.toHaveProperty('domains');
  });

  it('does not fall back from explicit empty array aliases, falls back only on null/absent, and clears both aliases', () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();

    const firstRender = renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domain: ['first.example'],
          domains: [],
          source: ['10.0.0.1'],
          sourceIP: [],
          port: '443',
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    let domainInput = screen.getByPlaceholderText('google.com, geosite:cn') as HTMLInputElement;
    let sourceIpInput = screen.getAllByPlaceholderText(
      '0.0.0.0/8, fc00::/7, geoip:ir',
    )[0] as HTMLInputElement;
    expect(domainInput.value).toBe('');
    expect(sourceIpInput.value).toBe('');

    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    let saved = onConfirm.mock.calls[0][0];
    expect(saved).not.toHaveProperty('domain');
    expect(saved).not.toHaveProperty('domains');
    expect(saved).not.toHaveProperty('sourceIP');
    expect(saved).not.toHaveProperty('source');

    firstRender.unmount();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domain: ['fallback.example'],
          domains: null,
          source: ['::0/0'],
          sourceIP: null,
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    domainInput = screen.getByPlaceholderText('google.com, geosite:cn') as HTMLInputElement;
    sourceIpInput = screen.getAllByPlaceholderText(
      '0.0.0.0/8, fc00::/7, geoip:ir',
    )[0] as HTMLInputElement;

    expect(domainInput.value).toBe('fallback.example');
    expect(sourceIpInput.value).toBe('::0/0');

    fireEvent.change(domainInput, { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    saved = onConfirm.mock.calls[1][0];
    expect(saved).not.toHaveProperty('domain');
    expect(saved).not.toHaveProperty('domains');
    expect(saved.sourceIP).toEqual(['::0/0']);
    expect(saved).not.toHaveProperty('source');
  });

  it('preserves comma-bearing domain/domains regexp matchers on unrelated edits, explicit regexp edits, and clears both aliases', () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();
    const regexpMatcher = 'regexp:^a{1,3}[.]example$';

    const domainsRender = renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domains: [regexpMatcher],
          user: ['user,alias@example.com'],
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const selects = screen.getAllByRole('combobox');
    const outboundSelect = selects[selects.length - 2];
    fireEvent.mouseDown(outboundSelect);
    fireEvent.click(screen.getByText('proxy', { selector: '.ant-select-item-option-content' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    let saved = onConfirm.mock.calls[0][0];
    expect(saved.domain).toEqual([regexpMatcher]);
    expect(saved.user).toEqual(['user,alias@example.com']);
    expect(saved.outboundTag).toBe('proxy');
    expect(saved).not.toHaveProperty('domains');

    domainsRender.unmount();

    const domainRender = renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domain: [regexpMatcher],
          port: '443',
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    // No-op save keeps single regex entry intact.
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    saved = onConfirm.mock.calls[1][0];
    expect(saved.domain).toEqual([regexpMatcher]);

    // Explicitly editing alongside another matcher preserves {1,3} while splitting at the outer comma.
    const domainInput = screen.getByPlaceholderText('google.com, geosite:cn') as HTMLInputElement;
    fireEvent.change(domainInput, { target: { value: `${regexpMatcher}, geosite:cn` } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    saved = onConfirm.mock.calls[2][0];
    expect(saved.domain).toEqual([regexpMatcher, 'geosite:cn']);

    // Explicitly clearing removes both domain and domains aliases.
    fireEvent.change(domainInput, { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    saved = onConfirm.mock.calls[3][0];
    expect(saved).not.toHaveProperty('domain');
    expect(saved).not.toHaveProperty('domains');

    domainRender.unmount();
  });

  it('decodes and preserves stored string aliases with whitespace, braces, or escapes verbatim without UI CSV re-tokenization', () => {
    mockUserSuggestions();
    expect(toMatcherEntries('full:a.example, full:b.example')).toEqual([
      'full:a.example',
      ' full:b.example',
    ]);
    expect(toMatcherEntries('regexp:^a{1,2}$,full:b.example')).toEqual([
      'regexp:^a{1',
      '2}$',
      'full:b.example',
    ]);
    expect(toMatcherEntries('full:a\\,b.example')).toEqual(['full:a\\', 'b.example']);

    const onConfirm = vi.fn();
    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domains: 'full:a.example, full:b.example',
          source: '10.0.0.1, 10.0.0.2',
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const selects = screen.getAllByRole('combobox');
    const outboundSelect = selects[selects.length - 2];
    fireEvent.mouseDown(outboundSelect);
    fireEvent.click(screen.getByText('proxy', { selector: '.ant-select-item-option-content' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const saved = onConfirm.mock.calls[0][0];
    expect(saved.domain).toBe('full:a.example, full:b.example');
    expect(saved.sourceIP).toBe('10.0.0.1, 10.0.0.2');
    expect(saved).not.toHaveProperty('domains');
    expect(saved).not.toHaveProperty('source');
  });

  it('rejects ambiguous inline edits to complex array matchers with an Advanced JSON error while still allowing preserve or clear', async () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();
    const complexMatcher = 'regexp:^a,b[.]example$';

    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domain: [complexMatcher],
          port: '443',
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    // Unrelated edit leaves the complex regex entry intact.
    const selects = screen.getAllByRole('combobox');
    const outboundSelect = selects[selects.length - 2];
    fireEvent.mouseDown(outboundSelect);
    fireEvent.click(screen.getByText('proxy', { selector: '.ant-select-item-option-content' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0].domain).toEqual([complexMatcher]);

    // Attempting an inline text edit fails validation rather than splitting at the bare comma.
    const domainInput = screen.getByPlaceholderText('google.com, geosite:cn') as HTMLInputElement;
    fireEvent.change(domainInput, { target: { value: `${complexMatcher}, geosite:cn` } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() => expect(screen.getByText(/Advanced JSON/i)).toBeTruthy());
    expect(onConfirm).toHaveBeenCalledTimes(1);

    // Clearing the field remains allowed.
    fireEvent.change(domainInput, { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    expect(onConfirm).toHaveBeenCalledTimes(2);
    expect(onConfirm.mock.calls[1][0]).not.toHaveProperty('domain');
  });

  it('allows inline edits when commas are inside a regexp character class', async () => {
    mockUserSuggestions();
    const onConfirm = vi.fn();
    const classMatcher = 'regexp:^[ab,]+[.]example$';

    renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domain: [classMatcher],
          port: '443',
          outboundTag: 'direct',
        }}
        inboundTags={[]}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const domainInput = screen.getByPlaceholderText('google.com, geosite:cn') as HTMLInputElement;
    fireEvent.change(domainInput, { target: { value: `${classMatcher}, geosite:cn` } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    await waitFor(() => expect(onConfirm).toHaveBeenCalledTimes(1));
    expect(onConfirm.mock.calls[0][0].domain).toEqual([classMatcher, 'geosite:cn']);
  });

  it('preserves untouched empty string and [""] matchers distinct from []/absent and guards inline edits', async () => {
    mockUserSuggestions();
    expect(toMatcherEntries([''])).toEqual(['']);
    expect(toMatcherEntries(['a.example', ''])).toEqual(['a.example', '']);
    expect(toMatcherEntries('')).toEqual(['']);
    expect(toMatcherEntries([])).toEqual([]);

    const onConfirm = vi.fn();
    const arrayEmptyRender = renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domains: [''],
          inboundTag: ['test'],
          outboundTag: 'direct',
        }}
        inboundTags={['test']}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const selects = screen.getAllByRole('combobox');
    const outboundSelect = selects[selects.length - 2];
    fireEvent.mouseDown(outboundSelect);
    fireEvent.click(screen.getByText('proxy', { selector: '.ant-select-item-option-content' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onConfirm.mock.calls[0][0].domain).toEqual(['']);
    expect(onConfirm.mock.calls[0][0].outboundTag).toBe('proxy');
    expect(onConfirm.mock.calls[0][0]).not.toHaveProperty('domains');

    const domainInput = screen.getByPlaceholderText('google.com, geosite:cn') as HTMLInputElement;
    fireEvent.change(domainInput, { target: { value: 'example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));
    await waitFor(() => expect(screen.getByText(/Advanced JSON/i)).toBeTruthy());
    expect(onConfirm).toHaveBeenCalledTimes(1);

    arrayEmptyRender.unmount();

    const stringEmptyRender = renderWithProviders(
      <RuleFormModal
        open
        rule={{
          type: 'field',
          domains: '',
          source: '',
          inboundTag: ['test'],
          outboundTag: 'direct',
        }}
        inboundTags={['test']}
        outboundTags={['direct', 'proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const stringSelects = screen.getAllByRole('combobox');
    const stringOutboundSelect = stringSelects[stringSelects.length - 2];
    fireEvent.mouseDown(stringOutboundSelect);
    fireEvent.click(screen.getByText('proxy', { selector: '.ant-select-item-option-content' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    expect(onConfirm).toHaveBeenCalledTimes(2);
    expect(onConfirm.mock.calls[1][0].domain).toBe('');
    expect(onConfirm.mock.calls[1][0].sourceIP).toBe('');
    expect(onConfirm.mock.calls[1][0]).not.toHaveProperty('domains');
    expect(onConfirm.mock.calls[1][0]).not.toHaveProperty('source');

    stringEmptyRender.unmount();
  });
});
