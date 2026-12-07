import { fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import type { AllSetting } from '@/models/setting';
import SecurityTab from '@/pages/settings/SecurityTab';
import { HttpUtil } from '@/utils';

function openApiTokenTab(mcpEnable: boolean) {
  vi.spyOn(HttpUtil, 'get').mockResolvedValue({ success: true, msg: '', obj: [] });
  render(
    <SecurityTab
      allSetting={{ mcpEnable } as AllSetting}
      updateSetting={vi.fn()}
      saveSetting={vi.fn()}
    />,
  );
  fireEvent.click(screen.getByRole('tab', { name: /API Token/ }));
}

describe('MCP endpoint in the API Token tab', () => {
  afterEach(() => {
    delete window.X_UI_BASE_PATH;
  });

  // A panel behind a custom URI path serves MCP under it; the bare /panel/api/mcp 404s.
  it('shows the endpoint under the panel base path when the MCP server is on', async () => {
    window.X_UI_BASE_PATH = '/secret-path/';
    openApiTokenTab(true);

    expect(
      await screen.findByText(`${window.location.origin}/secret-path/panel/api/mcp`),
    ).toBeTruthy();
  });

  it('does not advertise an endpoint that answers 404 while the MCP server is off', async () => {
    openApiTokenTab(false);

    await screen.findByRole('button', { name: /New token/ });
    expect(screen.queryByText(/\/panel\/api\/mcp$/)).toBeNull();
  });
});
