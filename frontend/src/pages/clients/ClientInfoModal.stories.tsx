import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { ConfigProvider } from 'antd';
import i18next from 'i18next';
import { expect, userEvent, waitFor, within } from 'storybook/test';

import faIR from '../../../../internal/web/translation/fa-IR.json';
import ClientInfoModal from './ClientInfoModal';

const LONG_EMAIL =
  'enterprise-workstation-with-a-very-long-client-identifier@customer.example.test';
const LONG_GROUP = 'Enterprise-customers-with-priority-routing-and-a-long-group-name';
const LONG_SUB_ID = 'enterprise-production-subscription-identifier-0001-long-custom-sub-id';
const LONG_COMMENT =
  'Primary production workstation with multi-region routing, a backup relay and long operator notes';
const SEEN_AT = Date.UTC(2026, 11, 7, 22, 42, 0);
const GB = 1024 ** 3;
const SHARE_REMARKS = ['Main-server-Netherlands-xhttp-1', 'Main-server-Netherlands-xhttp-2'];
const SHARE_LINKS = SHARE_REMARKS.map(
  (remark) =>
    `vless://56cf8ca6-c838-41ae-95d0-58e51ffae387@edge.example.test:443?type=xhttp&security=tls#${remark}`,
);
const INBOUNDS = {
  1: {
    id: 1,
    protocol: 'vless',
    remark: 'Germany-Frankfurt-primary-edge-relay-with-a-long-remark',
  },
  2: {
    id: 2,
    protocol: 'trojan',
    remark: 'Netherlands-Amsterdam-secondary-edge-relay-long-remark',
  },
  3: { id: 3, protocol: 'hysteria2', remark: 'Japan-Tokyo-backup' },
};
const SUB_SETTINGS = {
  enable: true,
  subURI: 'https://sub.example.test/sub/',
  subJsonEnable: true,
  subJsonURI: 'https://sub.example.test/json/',
  subClashEnable: true,
  subClashURI: 'https://sub.example.test/clash/',
  publicHost: '',
};

function Fixture({ rtl = false }: { rtl?: boolean }) {
  const [query] = useState(() => new QueryClient());
  const modal = (
    <QueryClientProvider client={query}>
      <ClientInfoModal
        open
        client={{
          email: LONG_EMAIL,
          subId: LONG_SUB_ID,
          uuid: '56cf8ca6-c838-41ae-95d0-58e51ffae387',
          password: 'a-long-trojan-password-generated-for-this-client-0001',
          auth: 'a-long-hysteria-auth-secret-generated-for-this-client-0001',
          group: LONG_GROUP,
          comment: LONG_COMMENT,
          enable: true,
          totalGB: 50 * GB,
          expiryTime: SEEN_AT + 25 * 86400000,
          inboundIds: [1, 2, 3],
          traffic: {
            up: 1.24 * GB,
            down: 8.37 * GB,
            lastOnline: SEEN_AT,
            lastSubFetch: SEEN_AT,
            resetCount: 1,
            resetMax: 3,
          },
        }}
        inboundsById={INBOUNDS}
        isOnline={false}
        subSettings={SUB_SETTINGS}
        onOpenChange={() => {}}
      />
    </QueryClientProvider>
  );
  return (
    <div dir={rtl ? 'rtl' : 'ltr'}>
      {rtl ? <ConfigProvider direction="rtl">{modal}</ConfigProvider> : modal}
    </div>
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
  // Axe still checks the grid layout's semantics; the existing tag and hint contrast is out of scope.
  parameters: {
    a11y: { context: '.ant-modal', config: { rules: [{ id: 'color-contrast', enabled: false }] } },
  },
  beforeEach: fakeApi,
} satisfies Meta<typeof Fixture>;
export default meta;
type Story = StoryObj<typeof meta>;

async function openModal(modalWidth?: number) {
  const dialog = await within(document.body).findByRole('dialog');
  await within(dialog).findByText(LONG_COMMENT);
  if (modalWidth) dialog.closest<HTMLElement>('.ant-modal')!.style.width = `${modalWidth}px`;
  await within(dialog).findByText(new RegExp(SHARE_REMARKS[1]!));
  await new Promise(requestAnimationFrame);
  return { dialog, body: dialog.querySelector<HTMLElement>('.ant-modal-body')! };
}

// The table can fit while a nonwrapping descendant spills past it, so every box is checked.
async function expectNothingOverflows(dialog: HTMLElement, body: HTMLElement) {
  await expect(body.scrollWidth).toBeLessThanOrEqual(body.clientWidth + 1);
  const bounds = body.getBoundingClientRect();
  const escaped = Array.from(body.querySelectorAll('*'))
    .filter((el) => {
      const box = el.getBoundingClientRect();
      return box.width > 0 && (box.left < bounds.left - 1 || box.right > bounds.right + 1);
    })
    .map((el) => `${el.tagName.toLowerCase()}.${el.getAttribute('class') ?? ''}`);
  await expect(escaped).toEqual([]);

  const title = dialog.querySelector<HTMLElement>('.ant-modal-title')!;
  await expect(title.scrollWidth).toBeLessThanOrEqual(title.clientWidth + 1);
}

async function expectFullShareLinkNames(body: HTMLElement) {
  const rows = Array.from(body.querySelectorAll<HTMLElement>('.link-row'));
  // SUB, JSON and Clash, then the two share links.
  await expect(rows).toHaveLength(5);
  for (const row of rows) {
    const name = row.querySelector<HTMLElement>('.link-row-title')!;
    await expect(name.scrollWidth).toBeLessThanOrEqual(name.clientWidth + 1);
    const box = row.getBoundingClientRect();
    for (const action of row.querySelectorAll('button')) {
      const actionBox = action.getBoundingClientRect();
      await expect(actionBox.left).toBeGreaterThanOrEqual(box.left);
      await expect(actionBox.right).toBeLessThanOrEqual(box.right);
    }
  }
}

export const LongValuesStayInsideTheModal: Story = {
  play: async () => {
    const { dialog, body } = await openModal();
    await expectNothingOverflows(dialog, body);

    const values = Array.from(body.querySelectorAll<HTMLElement>('.info-copy-value'));
    await expect(values).toHaveLength(4);
    for (const value of values) {
      const tag = value.querySelector<HTMLElement>('.info-large-tag')!;
      const copy = value.querySelector<HTMLElement>('button')!;
      await expect(tag.getBoundingClientRect().top).toBeCloseTo(
        copy.getBoundingClientRect().top,
        -1,
      );
      await expect(tag.getAttribute('title')).toBe(tag.textContent);
      const cell = value.closest('td')!.getBoundingClientRect();
      await expect(copy.getBoundingClientRect().right).toBeLessThanOrEqual(cell.right + 1);
    }

    // The ellipsis is display only: each copy button still copies the full value.
    const copied: string[] = [];
    const writeText = navigator.clipboard.writeText;
    navigator.clipboard.writeText = async (text) => void copied.push(text);
    try {
      for (const value of values) await userEvent.click(value.querySelector('button')!);
    } finally {
      navigator.clipboard.writeText = writeText;
    }
    await expect(copied).toEqual(
      values.map((value) => value.querySelector('.ant-tag')!.textContent),
    );
    await expect(copied[0]).toBe(LONG_SUB_ID);

    const dates = Array.from(body.querySelectorAll<HTMLElement>('.last-seen-date'));
    await expect(dates).toHaveLength(2);
    for (const date of dates) await expect(date.getClientRects()).toHaveLength(1);

    await userEvent.click(within(body).getByText(/^\+2/));
    // Measure only once the popover's zoom-in has settled, or every box reads as scaled down.
    const overflowList = await waitFor(() => {
      const list = document.querySelector<HTMLElement>('.chips-stack');
      const box = list?.getBoundingClientRect();
      if (!list || !box?.width || Math.abs(box.width - list.offsetWidth) > 0.5) {
        throw new Error('inbound overflow list not open yet');
      }
      return list;
    });
    const listBox = overflowList.getBoundingClientRect();
    for (const chip of overflowList.querySelectorAll<HTMLElement>('.ant-tag')) {
      await expect(chip.getBoundingClientRect().right).toBeLessThanOrEqual(listBox.right + 1);
    }
  },
};

const LOCALES = import.meta.glob<Record<string, unknown>>(
  '../../../../internal/web/translation/*.json',
  { eager: true, import: 'default' },
);

// Fixed layout pins the label column, so a long translated label must wrap
// inside it instead of painting over the value beside it.
export const DesktopLabelsFitInEveryLocale: Story = {
  beforeEach: () => {
    const originalLng = i18next.language;
    return async () => {
      await i18next.changeLanguage(originalLng);
    };
  },
  play: async () => {
    const { body } = await openModal();
    await expect(Object.keys(LOCALES).length).toBeGreaterThan(0);
    const tooWide: string[] = [];
    for (const [path, bundle] of Object.entries(LOCALES)) {
      const lng = path.slice(path.lastIndexOf('/') + 1, -'.json'.length);
      if (!i18next.hasResourceBundle(lng, 'translation')) {
        i18next.addResourceBundle(lng, 'translation', bundle, true, true);
      }
      await i18next.changeLanguage(lng);
      const attached = i18next.t('pages.clients.attachedInbounds');
      await within(body).findByText(attached);
      await new Promise(requestAnimationFrame);
      for (const label of body.querySelectorAll<HTMLElement>('.client-info-table td:first-child')) {
        if (label.scrollWidth > label.clientWidth + 1) tooWide.push(`${lng}: ${label.textContent}`);
      }
    }
    await expect(tooWide).toEqual([]);
  },
};

function phoneLayoutPlay() {
  return async () => {
    const { dialog, body } = await openModal();
    await expect(body.getBoundingClientRect().right).toBeLessThanOrEqual(window.innerWidth);
    await expectNothingOverflows(dialog, body);

    const labels = Array.from(body.querySelectorAll<HTMLElement>('tr > td:first-child'));
    // The compact rules must actually match the table, not just exist in the file.
    await expect(getComputedStyle(labels[0]!).fontSize).toBe('12px');
    await expect(getComputedStyle(labels[0]!.nextElementSibling!).paddingInlineStart).toBe('0px');
    await expect(labels[0]!.getBoundingClientRect().width).toBeLessThanOrEqual(120);
    for (const label of labels) {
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

    await expectFullShareLinkNames(body);
  };
}

const phoneViewport = (width: number) => ({
  parameters: {
    layout: 'fullscreen',
    viewport: {
      options: {
        [`phone${width}`]: {
          name: `Phone ${width}`,
          styles: { width: `${width}px`, height: '800px' },
        },
      },
    },
  },
  globals: { viewport: { value: `phone${width}`, isRotated: false } },
});

export const PhoneWidth360UsesACompactLayout: Story = {
  ...phoneViewport(360),
  play: phoneLayoutPlay(),
};
export const PhoneWidth390UsesACompactLayout: Story = {
  ...phoneViewport(390),
  play: phoneLayoutPlay(),
};

export const PhoneWidthRightToLeftStaysInside: Story = {
  ...phoneViewport(360),
  render: () => <Fixture rtl />,
  beforeEach: async () => {
    const originalLng = i18next.language;
    if (!i18next.hasResourceBundle('fa-IR', 'translation')) {
      i18next.addResourceBundle('fa-IR', 'translation', faIR, true, true);
    }
    await i18next.changeLanguage('fa-IR');
    return async () => {
      await i18next.changeLanguage(originalLng);
    };
  },
  play: async () => {
    const { dialog, body } = await openModal();
    await expect(getComputedStyle(body).direction).toBe('rtl');
    await expectNothingOverflows(dialog, body);
    await expectFullShareLinkNames(body);
  },
};
