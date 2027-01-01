import { fireEvent, screen, within } from '@testing-library/react';
import '@testing-library/jest-dom/vitest';
import { describe, expect, it, vi } from 'vitest';

import HostList from '@/pages/hosts/HostList';
import type { HostRecord } from '@/api/queries/useHostsQuery';
import type { InboundOption } from '@/schemas/client';
import { renderWithProviders } from './test-utils';

const sampleHosts: HostRecord[] = [
  {
    groupId: 'h1',
    remark: 'Primary EU',
    serverDescription: 'Frankfurt edge',
    sortOrder: 0,
    isDisabled: false,
    inboundIds: [5, 8],
    hosts: ['eu.example.com', 'eu2.example.com'],
    security: 'tls',
    tags: ['eu', 'fast'],
  },
  {
    groupId: 'h2',
    remark: 'Backup US',
    sortOrder: 1,
    isDisabled: true,
    inboundIds: [5],
    hosts: [],
    security: '',
    tags: [],
  },
];

const inboundOptions: InboundOption[] = [
  { id: 5, remark: 'VLESS Main', tag: 'inbound-5', protocol: 'vless', port: 443 },
  { id: 8, remark: 'Trojan Alt', tag: 'inbound-8', protocol: 'trojan', port: 8443 },
];

function makeProps(overrides: Partial<React.ComponentProps<typeof HostList>> = {}) {
  return {
    hosts: sampleHosts,
    inboundOptions,
    loading: false,
    isMobile: true,
    selectedGroupIds: [],
    onSelectionChange: vi.fn(),
    onAdd: vi.fn(),
    onEdit: vi.fn(),
    onDelete: vi.fn(),
    onToggleEnable: vi.fn(),
    onMove: vi.fn(),
    onReorder: vi.fn(),
    reordering: false,
    onBulkEnable: vi.fn(),
    onBulkDelete: vi.fn(),
    ...overrides,
  };
}

describe('HostList mobile card layout', () => {
  it('renders a table on desktop and cards on mobile', () => {
    const desktop = renderWithProviders(<HostList {...makeProps({ isMobile: false })} />);
    expect(desktop.container.querySelector('table')).not.toBeNull();
    expect(desktop.container.querySelector('.host-card')).toBeNull();
    desktop.unmount();

    const mobile = renderWithProviders(<HostList {...makeProps({ isMobile: true })} />);
    expect(mobile.container.querySelector('table')).toBeNull();
    const cards = mobile.container.querySelectorAll('.host-card');
    expect(cards).toHaveLength(2);
    expect(cards[0].getAttribute('data-row-key')).toBe('h1');
    expect(cards[1].getAttribute('data-row-key')).toBe('h2');
    expect(cards[1].classList.contains('is-disabled')).toBe(true);
  });

  it('counts and names the inherited address next to a named one', async () => {
    const mixed = [{ ...sampleHosts[0], hosts: ['', 'eu.example.com'] }];
    renderWithProviders(<HostList {...makeProps({ hosts: mixed })} />);
    expect(screen.getByText('eu.example.com')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /^Endpoint \(\+1\)/ }));
    expect(await screen.findByText('Inherits')).toBeInTheDocument();
  });

  it('displays endpoints, overflow chips, inbound labels, security, and optional tags', () => {
    renderWithProviders(<HostList {...makeProps()} />);

    const cards = document.querySelectorAll('.host-card');
    expect(cards[0].textContent).toContain('Primary EU');
    expect(cards[0].textContent).toContain('Frankfurt edge');
    expect(cards[0].textContent).toContain('eu.example.com');
    expect(cards[0].textContent).toContain('+1');
    expect(cards[0].textContent).toContain('VLESS Main');
    expect(cards[0].textContent).toContain('tls');
    expect(within(cards[0] as HTMLElement).getByText('eu')).toBeInTheDocument();
    expect(within(cards[0] as HTMLElement).getByText('fast')).toBeInTheDocument();

    expect(cards[1].textContent).toContain('Backup US');
    expect(cards[1].textContent).toContain('same');
  });

  it('names every icon-only card row by its field', () => {
    renderWithProviders(<HostList {...makeProps()} />);

    const rows = (card: HTMLElement) =>
      Array.from(card.querySelectorAll('.host-card-fields dt')).map((dt) => [
        dt.getAttribute('title'),
        within(dt as HTMLElement)
          .getByRole('img')
          .getAttribute('aria-label'),
        dt.nextElementSibling?.textContent,
      ]);
    const [first, second] = Array.from(document.querySelectorAll<HTMLElement>('.host-card'));
    expect(rows(first)).toEqual([
      ['Endpoint', 'Endpoint', 'eu.example.com+1tls'],
      ['Inbounds', 'Inbounds', 'VLESS Main+1'],
      ['Tags', 'Tags', 'eufast'],
    ]);
    expect(rows(second)).toEqual([
      ['Endpoint', 'Endpoint', 'Inheritssame'],
      ['Inbounds', 'Inbounds', 'VLESS Main'],
    ]);
  });

  it('supports select-all, per-card selection, and enable switch on mobile', () => {
    const onSelectionChange = vi.fn();
    const onToggleEnable = vi.fn();
    renderWithProviders(
      <HostList
        {...makeProps({
          selectedGroupIds: ['h1'],
          onSelectionChange,
          onToggleEnable,
        })}
      />,
    );

    const cards = document.querySelectorAll('.host-card');
    expect(cards[0].classList.contains('is-selected')).toBe(true);
    expect(cards[1].classList.contains('is-selected')).toBe(false);

    fireEvent.click(screen.getByRole('checkbox', { name: 'Backup US' }));
    expect(onSelectionChange).toHaveBeenCalledExactlyOnceWith(['h1', 'h2']);

    onSelectionChange.mockClear();
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all' }));
    expect(onSelectionChange).toHaveBeenCalledExactlyOnceWith(['h1', 'h2']);

    fireEvent.click(screen.getByRole('switch', { name: 'Enable: Primary EU' }));
    expect(onToggleEnable).toHaveBeenCalledWith(sampleHosts[0], false);
  });

  it('clears the selection from the select-all checkbox when every host is selected', () => {
    const onSelectionChange = vi.fn();
    renderWithProviders(
      <HostList {...makeProps({ selectedGroupIds: ['h1', 'h2'], onSelectionChange })} />,
    );

    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all' }));
    expect(onSelectionChange).toHaveBeenCalledExactlyOnceWith([]);
  });

  it('renders semantic keyboard-accessible buttons for +N overflow popovers', () => {
    renderWithProviders(<HostList {...makeProps()} />);

    const endpointOverflow = screen.getByRole('button', { name: 'Endpoint (+1): Primary EU' });
    const inboundOverflow = screen.getByRole('button', { name: 'Inbounds (+1): Primary EU' });
    expect(endpointOverflow.tagName).toBe('BUTTON');
    expect(inboundOverflow.tagName).toBe('BUTTON');
  });

  it('exposes edit, move up/down, and delete actions in the card dropdown menu', async () => {
    const onEdit = vi.fn();
    const onMove = vi.fn();
    const onDelete = vi.fn();
    renderWithProviders(<HostList {...makeProps({ onEdit, onMove, onDelete })} />);

    const moreButton = screen.getByRole('button', { name: 'more: Primary EU' });
    fireEvent.click(moreButton);

    const editItem = await screen.findByRole('menuitem', { name: 'Edit' });
    const moveUpItem = screen.getByRole('menuitem', { name: 'Move up' });
    const moveDownItem = screen.getByRole('menuitem', { name: 'Move down' });

    expect(moveUpItem.getAttribute('aria-disabled')).toBe('true');
    expect(moveDownItem.getAttribute('aria-disabled')).not.toBe('true');

    fireEvent.click(editItem);
    expect(onEdit).toHaveBeenCalledWith(sampleHosts[0]);

    fireEvent.click(moreButton);
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Move down' }));
    expect(onMove).toHaveBeenCalledWith(sampleHosts[0], 'down');

    fireEvent.click(moreButton);
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete' }));
    expect(onDelete).toHaveBeenCalledWith(sampleHosts[0]);
  });

  it('renders an empty state when there are no hosts on mobile', () => {
    renderWithProviders(<HostList {...makeProps({ hosts: [] })} />);
    expect(screen.getByText('Nothing here yet')).toBeInTheDocument();
    expect(document.querySelector('.host-card')).toBeNull();
    expect(document.querySelector('.card-bulk-bar')).toBeNull();
  });
});
