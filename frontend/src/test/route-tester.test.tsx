import { act, fireEvent, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

import RouteTester from '@/pages/xray/routing/RouteTester';
import { HttpUtil, Msg } from '@/utils';
import { renderWithProviders } from './test-utils';

afterEach(() => vi.restoreAllMocks());

// A rule on a user only matches when the test names one, so such rules looked dead.
it('asks the core about one user', async () => {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue(new Msg(true, '', []));
  const post = vi
    .spyOn(HttpUtil, 'post')
    .mockResolvedValue(new Msg(true, '', { matched: true, outboundTag: 'warp' }));
  renderWithProviders(<RouteTester inboundTags={[]} isMobile={false} />);

  fireEvent.change(screen.getByRole('textbox', { name: 'Domain or IP' }), {
    target: { value: 'example.com' },
  });
  fireEvent.change(screen.getByRole('textbox', { name: 'User' }), {
    target: { value: ' alice@test ' },
  });
  await act(async () => {
    fireEvent.click(screen.getByRole('button', { name: /Test Route/ }));
  });

  expect(post).toHaveBeenCalledWith(
    '/panel/api/xray/routeTest',
    expect.objectContaining({ domain: 'example.com', email: 'alice@test' }),
  );
  expect(screen.getByText('warp')).toBeTruthy();
});
