import { afterEach, describe, it, expect, vi } from 'vitest';
import { fireEvent, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

import RuleFormModal from '@/pages/xray/routing/RuleFormModal';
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
          rule={{ type: 'field', outboundTag: 'block', ruleTag: 'my-tag', enabled: true }}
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

  it('preserves the backend `source` key when editing a rule that uses it', () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
    const onConfirm = vi.fn();

    renderWithProviders(
      <RuleFormModal
        open
        rule={{ type: 'field', source: ['::0/0'], outboundTag: 'proxy' }}
        inboundTags={[]}
        outboundTags={['proxy']}
        balancerTags={[]}
        onClose={vi.fn()}
        onConfirm={onConfirm}
      />,
    );

    const sourceField = screen.getByLabelText('Source IPs') as HTMLInputElement;
    expect(sourceField.value).toBe('::0/0');
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }));

    const saved = onConfirm.mock.calls[0][0] as Record<string, unknown>;
    expect(saved).toMatchObject({ source: ['::0/0'] });
    expect(saved).not.toHaveProperty('sourceIP');
  });

  it('keeps the panel `sourceIP` key for rules created in the UI', () => {
    vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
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

    fireEvent.change(screen.getByLabelText('Source IPs'), {
      target: { value: '192.168.0.0/16' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    const saved = onConfirm.mock.calls[0][0] as Record<string, unknown>;
    expect(saved).toMatchObject({ sourceIP: ['192.168.0.0/16'] });
    expect(saved).not.toHaveProperty('source');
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
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    expect(onConfirm).toHaveBeenCalledWith(expect.objectContaining({ user: ['office-proxy'] }));
  });
});
