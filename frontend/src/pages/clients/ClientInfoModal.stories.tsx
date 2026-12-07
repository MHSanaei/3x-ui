import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, within } from 'storybook/test';

import ClientInfoModal from './ClientInfoModal';

const LONG_SUB_ID = 'enterprise-production-subscription-identifier-0001-long-custom-sub-id';
const LONG_COMMENT =
  'Primary production workstation with multi-region routing, a backup relay and long operator notes';
const SEEN_AT = Date.UTC(2026, 11, 7, 22, 42, 0);
const SHARE_REMARKS = ['Main-server-Netherlands-xhttp-1', 'Main-server-Netherlands-xhttp-2'];
const SHARE_LINKS = SHARE_REMARKS.map(
  (remark) =>
    `vless://56cf8ca6-c838-41ae-95d0-58e51ffae387@edge.example.test:443?type=xhttp&security=tls#${remark}`,
);

function Fixture() {
  const [query] = useState(() => new QueryClient());
  return (
    <QueryClientProvider client={query}>
      <ClientInfoModal
        open
        client={{
          email: 'long-values@example.test',
          subId: LONG_SUB_ID,
          uuid: '56cf8ca6-c838-41ae-95d0-58e51ffae387',
          password: 'a-long-trojan-password-generated-for-this-client-0001',
          comment: LONG_COMMENT,
          enable: true,
          totalGB: 0,
          expiryTime: 0,
          inboundIds: [],
          traffic: { lastOnline: SEEN_AT, lastSubFetch: SEEN_AT },
        }}
        inboundsById={{}}
        isOnline={false}
        onOpenChange={() => {}}
      />
    </QueryClientProvider>
  );
}

function fakeApi() {
  const original = window.fetch;
  window.fetch = (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, window.location.href);
    if (!url.pathname.startsWith('/panel/api/')) return original(input, init);
    const obj = url.pathname.includes('/clients/subLinks/') ? SHARE_LINKS : null;
    return Promise.resolve(Response.json({ success: true, msg: '', obj }));
  };
  return () => {
    window.fetch = original;
  };
}

const meta = {
  title: 'Pages/Clients/Client information',
  component: Fixture,
  // Layout-only story: the modal's existing tag and hint contrast is out of scope here.
  parameters: { a11y: { disable: true } },
  beforeEach: fakeApi,
} satisfies Meta<typeof Fixture>;
export default meta;
type Story = StoryObj<typeof meta>;

export const LongValuesStayInsideTheModal: Story = {
  play: async () => {
    const dialog = await within(document.body).findByRole('dialog');
    await within(dialog).findByText(LONG_COMMENT);
    const body = dialog.querySelector<HTMLElement>('.ant-modal-body')!;
    const table = body.querySelector<HTMLElement>('.info-table')!;

    // Subpixel rounding differs across zoom levels, hence the 1px slack.
    await expect(table.getBoundingClientRect().width).toBeLessThanOrEqual(body.clientWidth + 1);

    const values = Array.from(body.querySelectorAll<HTMLElement>('.info-copy-value'));
    await expect(values).toHaveLength(3);
    for (const value of values) {
      const tag = value.querySelector<HTMLElement>('.info-large-tag')!;
      const copy = value.querySelector<HTMLElement>('button')!;
      const cell = value.closest('td')!.getBoundingClientRect();
      await expect(tag.getBoundingClientRect().top).toBeCloseTo(
        copy.getBoundingClientRect().top,
        -1,
      );
      await expect(copy.getBoundingClientRect().right).toBeLessThanOrEqual(cell.right + 1);
      await expect(tag.getAttribute('title')).toBe(tag.textContent);
    }

    const lastSeen = body.querySelector<HTMLElement>('.hint')!;
    await expect(lastSeen.textContent).toMatch(/2026/);
    await expect(lastSeen.getBoundingClientRect().right).toBeLessThanOrEqual(
      lastSeen.closest('td')!.getBoundingClientRect().right + 1,
    );
    const dates = Array.from(lastSeen.querySelectorAll<HTMLElement>('.last-seen-date'));
    await expect(dates).toHaveLength(2);
    for (const date of dates) await expect(date.getClientRects()).toHaveLength(1);

    const comment = within(body).getByText(LONG_COMMENT);
    await expect(comment.scrollWidth).toBeLessThanOrEqual(comment.clientWidth + 1);
  },
};

const PHONE_MODAL_WIDTH = 343;

export const PhoneWidthUsesACompactLayout: Story = {
  play: async () => {
    const dialog = await within(document.body).findByRole('dialog');
    await within(dialog).findByText(LONG_COMMENT);
    dialog.closest<HTMLElement>('.ant-modal')!.style.width = `${PHONE_MODAL_WIDTH}px`;
    await new Promise(requestAnimationFrame);
    const body = dialog.querySelector<HTMLElement>('.ant-modal-body')!;
    const table = body.querySelector<HTMLElement>('.info-table')!;

    await expect(table.getBoundingClientRect().width).toBeLessThanOrEqual(body.clientWidth + 1);
    const labels = Array.from(table.querySelectorAll<HTMLElement>('tr > td:first-child'));
    await expect(labels[0]!.getBoundingClientRect().width).toBeLessThanOrEqual(120);
    for (const label of labels) {
      await expect(label.scrollWidth).toBeLessThanOrEqual(label.clientWidth + 1);
      const text = document.createRange();
      text.selectNodeContents(label);
      await expect({ label: label.textContent, lines: text.getClientRects().length }).toEqual({
        label: label.textContent,
        lines: 1,
      });
    }

    const [online, subFetch] = Array.from(body.querySelectorAll<HTMLElement>('.last-seen-item'));
    await expect(subFetch!.getBoundingClientRect().top).toBeGreaterThan(
      online!.getBoundingClientRect().bottom - 1,
    );
    for (const date of body.querySelectorAll<HTMLElement>('.last-seen-date')) {
      await expect(date.getClientRects()).toHaveLength(1);
    }

    await within(body).findByText(/Netherlands-xhttp-2/);
    const shareRows = Array.from(body.querySelectorAll<HTMLElement>('.link-row')).filter((row) =>
      SHARE_REMARKS.some((remark) => row.textContent?.includes(remark)),
    );
    await expect(shareRows).toHaveLength(SHARE_REMARKS.length);
    for (const row of shareRows) {
      const name = row.querySelector<HTMLElement>('.link-row-title')!;
      await expect(name.scrollWidth).toBeLessThanOrEqual(name.clientWidth + 1);
      for (const action of row.querySelectorAll('button')) {
        await expect(action.getBoundingClientRect().right).toBeLessThanOrEqual(
          row.getBoundingClientRect().right,
        );
      }
    }
  },
};
