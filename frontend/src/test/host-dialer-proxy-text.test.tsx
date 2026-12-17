import { fireEvent, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import HostSockoptForm from '@/pages/hosts/json-forms/HostSockoptForm';
import { HttpUtil, Msg } from '@/utils';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

afterEach(() => {
  vi.restoreAllMocks();
});

describe('Host Dialer Proxy', () => {
  it('serializes literal client tags and clears only dialerProxy without loading options', () => {
    const get = vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
    const post = vi.spyOn(HttpUtil, 'post').mockResolvedValue(new Msg(true, '', {}));
    const siblings = { tcpKeepAliveInterval: 0, tcpFastOpen: false };
    const savedTag = 'host-g-example';
    const onChange = vi.fn<(sockoptParams: string) => void>();
    const queryClient = makeTestQueryClient();
    renderWithProviders(
      <HostSockoptForm
        value={JSON.stringify({ ...siblings, dialerProxy: savedTag })}
        onChange={onChange}
      />,
      { queryClient },
    );

    const textbox = screen.getByRole<HTMLInputElement>('textbox', { name: 'Dialer Proxy' });
    expect(textbox.value).toBe(savedTag);
    expect(onChange).not.toHaveBeenCalled();

    for (const tag of ['Custom.Proxy-01', 'host-remote']) {
      onChange.mockClear();
      fireEvent.change(textbox, { target: { value: tag } });
      expect(textbox.value).toBe(tag);
      expect(JSON.parse(onChange.mock.lastCall![0])).toEqual({ ...siblings, dialerProxy: tag });
    }

    onChange.mockClear();
    fireEvent.click(screen.getByRole('button', { name: 'Clear' }));
    expect(textbox.value).toBe('');
    expect(JSON.parse(onChange.mock.lastCall![0])).toEqual(siblings);
    expect(queryClient.getQueryCache().getAll()).toEqual([]);
    expect(get).not.toHaveBeenCalled();
    expect(post).not.toHaveBeenCalled();
  });

  it('removes the override when Sockopts is switched off and starts empty when switched on', () => {
    const onChange = vi.fn<(sockoptParams: string) => void>();
    renderWithProviders(<HostSockoptForm value='{"dialerProxy":"my-proxy"}' onChange={onChange} />);

    const toggle = screen.getByRole('switch', { name: 'Sockopts' });
    expect(toggle.getAttribute('aria-checked')).toBe('true');
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Dialer Proxy' }).value).toBe(
      'my-proxy',
    );

    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-checked')).toBe('false');
    expect(screen.queryByRole('textbox', { name: 'Dialer Proxy' })).toBeNull();
    expect(onChange).toHaveBeenLastCalledWith('');

    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-checked')).toBe('true');
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Dialer Proxy' }).value).toBe('');
  });
});
