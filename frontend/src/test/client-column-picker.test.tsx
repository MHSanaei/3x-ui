import { useMemo } from 'react';
import { Table } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import ClientColumnPicker from '@/pages/clients/ClientColumnPicker';
import {
  clientColumnOptions,
  hideClientColumns,
  useHiddenClientColumns,
} from '@/pages/clients/columnVisibility';

interface Row {
  email: string;
}

function ClientsTable({ hasGroups = true }: { hasGroups?: boolean }) {
  const [hidden, setHidden] = useHiddenClientColumns();
  const base = useMemo<ColumnsType<Row>>(
    () => [
      { title: 'Actions & Enabled', key: 'actionsEnable', render: () => 'act' },
      { title: 'Client', key: 'email', dataIndex: 'email' },
      { title: 'Group', key: 'group', hidden: !hasGroups, render: () => 'g' },
      { title: 'Status & Speed', key: 'statusSpeed', render: () => '—' },
      { title: 'Remaining', key: 'remaining', render: () => '1 GB' },
    ],
    [hasGroups],
  );
  return (
    <>
      <ClientColumnPicker
        options={clientColumnOptions(base)}
        hidden={hidden}
        onChange={setHidden}
      />
      <Table<Row>
        rowKey="email"
        columns={hideClientColumns(base, hidden)}
        dataSource={[{ email: 'alice' }]}
        pagination={false}
      />
    </>
  );
}

function headers(): string[] {
  return Array.from(document.querySelectorAll('thead th')).map((th) => th.textContent ?? '');
}

function openPicker(): HTMLElement {
  fireEvent.click(screen.getByRole('button', { name: /Columns/ }));
  return document.querySelector('.ant-dropdown') as HTMLElement;
}

function tick(menu: HTMLElement, label: string) {
  fireEvent.click(within(menu).getByRole('checkbox', { name: label }));
}

afterEach(() => {
  localStorage.clear();
  vi.restoreAllMocks();
});

describe('clients column picker', () => {
  it('keeps a column the admin hid hidden on the next visit', () => {
    const first = render(<ClientsTable />);
    tick(openPicker(), 'Status & Speed');
    expect(headers()).toEqual(['Actions & Enabled', 'Client', 'Group', 'Remaining']);
    first.unmount();

    render(<ClientsTable />);
    expect(headers()).toEqual(['Actions & Enabled', 'Client', 'Group', 'Remaining']);
  });

  it('stays open while columns are ticked, so several can be changed in one go', () => {
    render(<ClientsTable />);
    const menu = openPicker();
    tick(menu, 'Status & Speed');
    tick(menu, 'Remaining');

    expect(menu.classList.contains('ant-dropdown-hidden')).toBe(false);
    expect(headers()).toEqual(['Actions & Enabled', 'Client', 'Group']);
  });

  it('never hides or offers the client column, even from a tampered stored value', () => {
    localStorage.setItem('clientsHiddenColumns', JSON.stringify(['email', 'statusSpeed', 'gone']));
    render(<ClientsTable />);

    expect(headers()).toEqual(['Actions & Enabled', 'Client', 'Group', 'Remaining']);
    expect(within(openPicker()).queryByRole('checkbox', { name: 'Client' })).toBeNull();
  });

  it('falls back to all columns when the stored value is not valid JSON', () => {
    localStorage.setItem('clientsHiddenColumns', '{not json');
    render(<ClientsTable />);
    expect(headers()).toEqual([
      'Actions & Enabled',
      'Client',
      'Group',
      'Status & Speed',
      'Remaining',
    ]);
  });

  it('keeps Group hidden through edits made while no groups exist', () => {
    localStorage.setItem('clientsHiddenColumns', JSON.stringify(['group']));
    const noGroups = render(<ClientsTable hasGroups={false} />);
    const menu = openPicker();
    expect(within(menu).queryByRole('checkbox', { name: 'Group' })).toBeNull();
    tick(menu, 'Status & Speed');
    noGroups.unmount();

    render(<ClientsTable hasGroups />);
    expect(headers()).toEqual(['Actions & Enabled', 'Client', 'Remaining']);
  });

  it('migrates legacy online+speed and actions+enable only when both keys were hidden', () => {
    localStorage.setItem('clientsHiddenColumns', JSON.stringify(['actions']));
    const onlyActions = render(<ClientsTable />);
    expect(headers()).toContain('Actions & Enabled');
    onlyActions.unmount();

    localStorage.setItem('clientsHiddenColumns', JSON.stringify(['enable']));
    const onlyEnable = render(<ClientsTable />);
    expect(headers()).toContain('Actions & Enabled');
    onlyEnable.unmount();

    localStorage.setItem('clientsHiddenColumns', JSON.stringify(['actions', 'enable']));
    const bothActions = render(<ClientsTable />);
    expect(headers()).not.toContain('Actions & Enabled');
    bothActions.unmount();

    localStorage.setItem('clientsHiddenColumns', JSON.stringify(['speed']));
    const onlySpeed = render(<ClientsTable />);
    expect(headers()).toContain('Status & Speed');
    onlySpeed.unmount();

    localStorage.setItem('clientsHiddenColumns', JSON.stringify(['online', 'speed']));
    const bothOnlineSpeed = render(<ClientsTable />);
    expect(headers()).not.toContain('Status & Speed');
    bothOnlineSpeed.unmount();
  });

  it('persists explicit actionsEnable hide across reload and tolerates blocked storage', () => {
    const first = render(<ClientsTable />);
    tick(openPicker(), 'Actions & Enabled');
    expect(headers()).not.toContain('Actions & Enabled');
    first.unmount();

    const second = render(<ClientsTable />);
    expect(headers()).not.toContain('Actions & Enabled');
    second.unmount();

    localStorage.clear();
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('Quota exceeded', 'QuotaExceededError');
    });
    render(<ClientsTable />);
    tick(openPicker(), 'Remaining');
    expect(headers()).not.toContain('Remaining');
  });
});
