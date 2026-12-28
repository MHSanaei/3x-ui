import { useState, type ComponentProps } from 'react';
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
const inboundsWith = (flowCapable: boolean) => ({
  1: {
    id: 1,
    protocol: 'vless',
    remark: 'Germany-Frankfurt-primary-edge-relay-with-a-long-remark',
    tlsFlowCapable: flowCapable,
  },
  2: {
    id: 2,
    protocol: 'trojan',
    remark: 'Netherlands-Amsterdam-secondary-edge-relay-long-remark',
  },
  3: { id: 3, protocol: 'hysteria2', remark: 'Japan-Tokyo-backup' },
});
const SUB_SETTINGS = {
  enable: true,
  subURI: 'https://sub.example.test/sub/',
  subJsonEnable: true,
  subJsonURI: 'https://sub.example.test/json/',
  subClashEnable: true,
  subClashURI: 'https://sub.example.test/clash/',
  publicHost: '',
};

type ShownClient = NonNullable<ComponentProps<typeof ClientInfoModal>['client']>;

function Fixture({
  rtl = false,
  flowCapable = true,
  overrides = {},
  tsubasa = false,
}: {
  rtl?: boolean;
  flowCapable?: boolean;
  overrides?: Partial<ShownClient>;
  tsubasa?: boolean;
}) {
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
          ...overrides,
        }}
        inboundsById={
          tsubasa
            ? { 4: { id: 4, protocol: 'tsubasa', remark: 'Tsubasa' } }
            : inboundsWith(flowCapable)
        }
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

async function openModal() {
  const dialog = await within(document.body).findByRole('dialog');
  await within(dialog).findByText(LONG_COMMENT);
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
  await expect(bounds.left).toBeGreaterThanOrEqual(0);
  await expect(bounds.right).toBeLessThanOrEqual(window.innerWidth);
}

// Every label, value, hint and button stays inside its own box or value cell, on both sides.
function strayBoxes(body: HTMLElement) {
  const containers = [
    ...body.querySelectorAll<HTMLElement>('.client-info-box'),
    ...body.querySelectorAll<HTMLElement>('.client-info-ids dd'),
  ];
  return containers.flatMap((container) => {
    const outer = container.getBoundingClientRect();
    return Array.from(container.querySelectorAll<HTMLElement>('*'))
      .filter((el) => {
        const box = el.getBoundingClientRect();
        return box.width > 0 && (box.left < outer.left - 1 || box.right > outer.right + 1);
      })
      .map((el) => `${container.className || 'dd'} > ${el.textContent?.trim() || el.tagName}`);
  });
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

// Each identifier reads on its label's row, in one shared value column.
async function expectValuesBesideLabels(body: HTMLElement) {
  const ids = body.querySelector<HTMLElement>('.client-info-ids')!;
  const rows = Array.from(ids.querySelectorAll<HTMLElement>('dt')).map((label) => ({
    label,
    value: label.nextElementSibling as HTMLElement,
  }));
  await expect(rows.map(({ label }) => label.textContent)).toEqual([
    'Subscription ID',
    'UUID',
    'Password',
    'Auth',
    'Attached inbounds',
    'Created',
    'Updated',
  ]);
  const valueLeft = rows[0]!.value.getBoundingClientRect().left;
  for (const { label, value } of rows) {
    const labelBox = label.getBoundingClientRect();
    const valueBox = value.getBoundingClientRect();
    await expect(valueBox.left).toBeCloseTo(valueLeft, 0);
    await expect(valueBox.top).toBeLessThan(labelBox.bottom);
    await expect(valueBox.bottom).toBeGreaterThan(labelBox.top);
  }
  for (const tag of ids.querySelectorAll<HTMLElement>('.client-info-id')) {
    await expect(tag.scrollWidth).toBeLessThanOrEqual(tag.clientWidth + 1);
    await expect(tag.getAttribute('title')).toBe(tag.textContent);
  }

  const [created, updated] = rows.slice(-2).map(({ value }) => value);
  await expect(updated!.getBoundingClientRect().top).toBeGreaterThanOrEqual(
    created!.getBoundingClientRect().bottom,
  );
  for (let el: HTMLElement | null = created!; el && el !== body; el = el.parentElement) {
    await expect(getComputedStyle(el).opacity).toBe('1');
  }
}

async function expectSections(body: HTMLElement) {
  const sections = Array.from(body.querySelectorAll<HTMLElement>('.client-info-section'));
  await expect(sections.map((section) => section.textContent)).toEqual([
    'Usage',
    'Limits',
    'Identifiers',
  ]);
  const header = body.querySelector<HTMLElement>('.client-info-header')!;
  for (const text of ['Enabled', 'Offline', LONG_GROUP, 'Flow: None', LONG_COMMENT]) {
    // The modal's zoom-in leaves it transparent for a moment after it opens.
    await waitFor(() => expect(within(header).getByText(text)).toBeVisible());
  }
}

function usageBoxes(body: HTMLElement) {
  const [traffic, duration] = Array.from(
    body.querySelectorAll<HTMLElement>('.client-info-usage > .client-info-box'),
  ).map((box) => box.getBoundingClientRect());
  return { traffic: traffic!, duration: duration! };
}

export const LongValuesStayInsideTheModal: Story = {
  play: async () => {
    const { dialog, body } = await openModal();
    await expectNothingOverflows(dialog, body);
    await expectSections(body);
    await expectValuesBesideLabels(body);

    await expect(strayBoxes(body)).toEqual([]);
    const { traffic, duration } = usageBoxes(body);
    await expect(duration.top).toBeCloseTo(traffic.top, 0);
    await expect(duration.left).toBeGreaterThanOrEqual(traffic.right);

    // Each copy button copies the raw identifier, whatever the tag shows.
    const copied: string[] = [];
    const writeText = navigator.clipboard.writeText;
    navigator.clipboard.writeText = async (text) => void copied.push(text);
    try {
      for (const button of within(
        body.querySelector<HTMLElement>('.client-info-ids')!,
      ).getAllByRole('button', { name: 'Copy' })) {
        await userEvent.click(button);
      }
    } finally {
      navigator.clipboard.writeText = writeText;
    }
    await expect(copied).toEqual([
      LONG_SUB_ID,
      '56cf8ca6-c838-41ae-95d0-58e51ffae387',
      'a-long-trojan-password-generated-for-this-client-0001',
      'a-long-hysteria-auth-secret-generated-for-this-client-0001',
    ]);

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

// A VLESS inbound without TLS/REALITY flow support (here XHTTP) gives the editor
// no Flow field, so the info header must not warn about an unset flow either.
export const NoFlowTagWhenNoInboundTakesAFlow: Story = {
  render: () => <Fixture flowCapable={false} />,
  play: async () => {
    const { body } = await openModal();
    const tags = body.querySelector<HTMLElement>('.client-info-tags')!;
    await waitFor(() => expect(within(tags).getByText('Enabled')).toBeVisible());
    await expect(within(tags).queryByText(/^Flow/)).toBeNull();
  },
};

const viewport = (width: number) => ({
  parameters: {
    layout: 'fullscreen',
    viewport: {
      options: {
        [`w${width}`]: { name: `${width}px`, styles: { width: `${width}px`, height: '800px' } },
      },
    },
  },
  globals: { viewport: { value: `w${width}`, isRotated: false } },
});

const LOCALES = import.meta.glob<Record<string, unknown>>(
  '../../../../internal/web/translation/*.json',
  { eager: true, import: 'default' },
);

// On a phone the label column is capped at 40% so values keep room; a long
// translated label must wrap inside it instead of widening it or spilling over.
export const PhoneLabelsFitInEveryLocale: Story = {
  ...viewport(320),
  beforeEach: () => {
    const originalLng = i18next.language;
    return async () => {
      await i18next.changeLanguage(originalLng);
    };
  },
  play: async () => {
    const { body } = await openModal();
    await expect(Object.keys(LOCALES).length).toBeGreaterThan(0);
    const ids = body.querySelector<HTMLElement>('.client-info-ids')!;
    const LABELS = '.client-info-ids dt, .client-info-label';
    await expect(body.querySelectorAll(LABELS)).toHaveLength(11);
    const tooWide: string[] = [];
    for (const [path, bundle] of Object.entries(LOCALES)) {
      const lng = path.slice(path.lastIndexOf('/') + 1, -'.json'.length);
      if (!i18next.hasResourceBundle(lng, 'translation')) {
        i18next.addResourceBundle(lng, 'translation', bundle, true, true);
      }
      await i18next.changeLanguage(lng);
      await within(body).findByText(i18next.t('pages.clients.attachedInbounds'));
      await new Promise(requestAnimationFrame);
      for (const label of body.querySelectorAll<HTMLElement>(LABELS)) {
        const spills = label.scrollWidth > label.clientWidth + 1;
        const widens = label.tagName === 'DT' && label.offsetWidth > ids.clientWidth * 0.4 + 1;
        if (spills || widens) tooWide.push(`${lng}: ${label.textContent}`);
      }
      tooWide.push(...strayBoxes(body).map((stray) => `${lng}: ${stray}`));
      if (body.scrollWidth > body.clientWidth + 1) tooWide.push(`${lng}: modal body overflows`);
    }
    await expect(tooWide).toEqual([]);
  },
};

function phoneLayoutPlay() {
  return async () => {
    const { dialog, body } = await openModal();
    await expectNothingOverflows(dialog, body);
    await expect(strayBoxes(body)).toEqual([]);
    await expectSections(body);
    await expectValuesBesideLabels(body);

    const { traffic, duration } = usageBoxes(body);
    await expect(duration.top).toBeGreaterThanOrEqual(traffic.bottom);

    const idsWidth = body.querySelector<HTMLElement>('.client-info-ids')!.clientWidth;
    for (const label of body.querySelectorAll<HTMLElement>('.client-info-ids dt')) {
      await expect(label.getBoundingClientRect().width).toBeLessThanOrEqual(idsWidth * 0.4 + 1);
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

export const PhoneWidth360UsesACompactLayout: Story = {
  ...viewport(360),
  play: phoneLayoutPlay(),
};
export const PhoneWidth390UsesACompactLayout: Story = {
  ...viewport(390),
  play: phoneLayoutPlay(),
};

// Either side of the 480px container query: one column just below it, two just above.
function breakpointPlay(compact: boolean) {
  return async () => {
    const { dialog, body } = await openModal();
    const style = getComputedStyle(body);
    const width = body.clientWidth - parseFloat(style.paddingLeft) - parseFloat(style.paddingRight);
    await expect(width <= 480).toBe(compact);
    await expectNothingOverflows(dialog, body);
    await expect(strayBoxes(body)).toEqual([]);
    const { traffic, duration } = usageBoxes(body);
    if (compact) {
      await expect(duration.top).toBeGreaterThanOrEqual(traffic.bottom);
      // Only the compact layout gives a share link name its own full line.
      await expectFullShareLinkNames(body);
    } else {
      await expect(duration.left).toBeGreaterThanOrEqual(traffic.right);
    }
  };
}

export const JustBelowTheCompactBreakpoint: Story = {
  ...viewport(520),
  play: breakpointPlay(true),
};
export const JustAboveTheCompactBreakpoint: Story = {
  ...viewport(560),
  play: breakpointPlay(false),
};

export const PhoneWidthRightToLeftStaysInside: Story = {
  ...viewport(360),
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
    await expect(strayBoxes(body)).toEqual([]);
    await expectFullShareLinkNames(body);
  },
};

const DAY_MS = 86_400_000;

// No quota, a start delayed until first use, and a stored flow that no attached
// inbound takes any more: each still reads as the client actually has it.
export const UnlimitedDelayedAndLeftoverFlow: Story = {
  render: () => (
    <Fixture
      flowCapable={false}
      overrides={{ totalGB: 0, expiryTime: -7 * DAY_MS, flow: 'xtls-rprx-vision' }}
    />
  ),
  play: async () => {
    const { dialog, body } = await openModal();
    await expectNothingOverflows(dialog, body);
    const [traffic, duration] = Array.from(
      body.querySelectorAll<HTMLElement>('.client-info-usage > .client-info-box'),
    );
    await expect(within(traffic!).getByText(/\/ ∞$/)).toBeTruthy();
    await expect(within(traffic!).queryByText(/Remaining/)).toBeNull();
    const start = within(duration!).getByText('Start After First Use: \u20667d\u2069');
    await expect(start.closest('.ant-tag')!.className).toMatch(/ant-tag-blue/);
    const tags = body.querySelector<HTMLElement>('.client-info-tags')!;
    await waitFor(() => expect(within(tags).getByText('Flow: xtls-rprx-vision')).toBeVisible());
  },
};

// A used-up quota, a past expiry and every renewal spent all show as exhausted.
export const DepletedAndExpired: Story = {
  render: () => (
    <Fixture
      overrides={{
        totalGB: 10 * GB,
        expiryTime: SEEN_AT - 3 * DAY_MS,
        traffic: {
          up: 4 * GB,
          down: 7 * GB,
          lastOnline: SEEN_AT,
          lastSubFetch: SEEN_AT,
          resetCount: 3,
          resetMax: 3,
        },
      }}
    />
  ),
  play: async () => {
    const { dialog, body } = await openModal();
    await expectNothingOverflows(dialog, body);
    const [traffic, duration] = Array.from(
      body.querySelectorAll<HTMLElement>('.client-info-usage > .client-info-box'),
    );
    const left = within(traffic!).getByText('0 B');
    await expect(left.closest('.ant-tag')!.className).toMatch(/ant-tag-red/);
    const renewals = within(duration!).getByText('3 / 3');
    await expect(renewals.closest('.ant-tag')!.className).toMatch(/ant-tag-red/);
    await expect(within(duration!).getByText(/ ago$/)).toBeTruthy();
  },
};

export const TsubasaRecordedTraffic: Story = {
  args: {
    tsubasa: true,
    overrides: { inboundIds: [4], traffic: { up: 1024, down: 2048 }, totalGB: 0, subId: '' },
  },
  play: async () => {
    const dialog = await within(document.body).findByRole('dialog');
    const canvas = within(dialog);
    const recorded = canvas.getByRole('button', { name: /^Recorded:/ });
    await waitFor(() => expect(recorded).toBeVisible());
    await expect(recorded).toHaveTextContent('Recorded: 3.00 KB (↑ 1.00 KB / ↓ 2.00 KB)');
    await expect(canvas.getByText('Manage this client in the Tsubasa inbound.')).toBeVisible();
    await expect(canvas.queryByRole('button', { name: /IP Log/i })).toBeNull();
    await expect(canvas.queryByRole('button', { name: /HWID Log/i })).toBeNull();
  },
};
