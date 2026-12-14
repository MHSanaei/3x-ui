import { act, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import InboundTagPreview from '@/pages/inbounds/form/InboundTagPreview';
import { HttpUtil, Msg } from '@/utils';
import type { InboundTagChangeCheck } from '@/generated/types';

import { renderWithProviders } from './test-utils';

const post = vi.mocked(HttpUtil.post);

function checkResult(overrides: Partial<InboundTagChangeCheck> = {}): InboundTagChangeCheck {
  return {
    unchanged: false,
    valid: true,
    reason: '',
    routingRefs: 0,
    loopbackRefs: 0,
    ...overrides,
  };
}

function renderPreview(initialTag: string) {
  const control = { setTag: (_tag: string) => {} };
  function Harness() {
    const [tag, setTag] = useState(initialTag);
    control.setTag = setTag;
    return <InboundTagPreview inboundId={7} originalTag="in-443-tcp" tag={tag} />;
  }
  renderWithProviders(<Harness />);
  return control;
}

beforeEach(() => {
  post.mockReset();
});

describe('InboundTagPreview', () => {
  it('explains unchanged and automatic targets without calling the API', async () => {
    const control = renderPreview('in-443-tcp');
    expect(screen.getByText(/Advisory only/)).toBeTruthy();
    expect(screen.getByText(/The ID is unchanged/)).toBeTruthy();
    expect(post).not.toHaveBeenCalled();

    act(() => control.setTag(''));
    await waitFor(() =>
      expect(screen.getByText(/Leave empty to generate an ID automatically/)).toBeTruthy(),
    );
    expect(post).not.toHaveBeenCalled();
  });

  it('shows the routing and loopback impact for a usable tag', async () => {
    post.mockResolvedValue(new Msg(true, '', checkResult({ routingRefs: 2, loopbackRefs: 1 })));
    renderPreview('renamed-443');
    await waitFor(() => expect(screen.getByText(/2 routing rule/)).toBeTruthy());
    expect(screen.getByText(/1 loopback outbound/)).toBeTruthy();
    expect(post).toHaveBeenCalledWith(
      '/panel/api/inbounds/checkTag',
      { inboundId: 7, newTag: 'renamed-443' },
      expect.objectContaining({ silent: true }),
    );
  });

  it('shows an in-use advisory', async () => {
    post.mockResolvedValue(new Msg(true, '', checkResult({ valid: false, reason: 'in-use' })));
    renderPreview('renamed-443');
    await waitFor(() => expect(screen.getByText(/already used by another inbound/)).toBeTruthy());
    expect(screen.getByText(/may not be usable/)).toBeTruthy();
  });

  it('ignores a late response for an earlier input', async () => {
    let resolveFirst!: (value: Msg<InboundTagChangeCheck>) => void;
    let resolveSecond!: (value: Msg<InboundTagChangeCheck>) => void;
    let calls = 0;
    post.mockImplementation(() => {
      calls += 1;
      return new Promise((resolve) => {
        if (calls === 1) resolveFirst = resolve;
        else resolveSecond = resolve;
      });
    });
    const control = renderPreview('renamed-one');
    await waitFor(() => expect(calls).toBe(1));
    act(() => control.setTag('renamed-two'));
    await waitFor(() => expect(calls).toBe(2));
    await act(async () => {
      resolveSecond(new Msg(true, '', checkResult({ valid: false, reason: 'in-use' })));
      await Promise.resolve();
    });
    await waitFor(() => expect(screen.getByText(/already used by another inbound/)).toBeTruthy());
    await act(async () => {
      resolveFirst(new Msg(true, '', checkResult({ routingRefs: 3 })));
      await Promise.resolve();
    });
    expect(screen.queryByText(/3 routing rule/)).toBeNull();
    expect(screen.getByText(/already used by another inbound/)).toBeTruthy();
  });
});
