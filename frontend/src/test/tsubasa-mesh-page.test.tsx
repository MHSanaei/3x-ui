import '@testing-library/jest-dom/vitest';
import { screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi, beforeEach } from 'vitest';
import { MemoryRouter } from 'react-router';

import { httpRequest } from '@/api/http-init';
import { keys } from '@/api/queryKeys';
import { visiblePanelRoutes } from '@/routes/panelRoutes';
import TsubasaMeshPage from '@/pages/mesh/TsubasaMeshPage';
import { makeTestQueryClient, renderWithProviders } from './test-utils';

vi.mock('@/api/http-init', () => ({ httpRequest: vi.fn() }));
vi.mock('@/layouts/AppSidebar', () => ({ default: () => null }));

const request = vi.mocked(httpRequest);
beforeEach(() => {
  request.mockReset();
});

function mount(defaults: Record<string, unknown>) {
  const queryClient = makeTestQueryClient();
  queryClient.setQueryData(keys.settings.defaults(), defaults);
  return renderWithProviders(
    <MemoryRouter>
      <TsubasaMeshPage />
    </MemoryRouter>,
    { queryClient },
  );
}

describe('Mesh page admission', () => {
  it.each([{}, { tsubasaMeshAdmitted: false }, { tsubasaMeshAdmitted: 'true' }])(
    'direct route is harmless without the exact server Boolean admission: %j',
    (defaults) => {
      mount(defaults);
      expect(screen.getByText('Not available or status not yet loaded')).toBeVisible();
      expect(screen.queryByText('Isolated Tsubasa Mesh')).toBeNull();
      expect(request).not.toHaveBeenCalled();
    },
  );

  it('uses the admitted page and only explicit status loading, not an implicit probe', async () => {
    const user = userEvent.setup();
    request.mockResolvedValueOnce({
      ok: true,
      status: 200,
      statusText: 'OK',
      data: { success: true, obj: { available: false } },
    });
    mount({ tsubasaMeshAdmitted: true });
    expect(screen.getByText('Isolated Tsubasa Mesh')).toBeVisible();
    expect(request).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(request).toHaveBeenCalledTimes(1);
    expect(request).toHaveBeenCalledWith(
      'GET',
      '/panel/api/tsubasaMesh/status',
      undefined,
      expect.objectContaining({ retryCsrf: false }),
    );
    expect(screen.queryByRole('button', { name: 'Invite relay' })).toBeNull();
  });

  it('keeps the route manifest available for direct guarding, but excludes it from shared navigation unless admitted', () => {
    expect(visiblePanelRoutes(false).some((route) => route.path === '/mesh')).toBe(false);
    expect(visiblePanelRoutes(true).filter((route) => route.path === '/mesh')).toHaveLength(1);
  });
});
