import { fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Button, Checkbox, Dropdown, Switch, Tag } from 'antd';
import { describe, expect, it, vi } from 'vitest';

import ClientTrafficCell from '@/components/clients/ClientTrafficCell';
import { ThemeProvider } from '@/hooks/useTheme';
import { ClientInboundChips } from '@/pages/clients/RowCells';
import { isRowInfoClick } from '@/pages/clients/rowClick';
import type { InboundOption } from '@/hooks/useClients';

const INBOUNDS: Record<number, InboundOption> = {
  1: { id: 1, tag: 'in-vless', remark: 'DE', protocol: 'vless' },
  2: { id: 2, tag: 'in-trojan', remark: 'NL', protocol: 'trojan' },
};

function Row({ onInfo }: { onInfo: () => void }) {
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions, jsx-a11y/click-events-have-key-events
    <div
      data-testid="row"
      onClick={(e) => {
        if (isRowInfoClick(e)) onInfo();
      }}
    >
      <span>alice@example.test</span>
      <Button>edit</Button>
      <Switch aria-label="enabled" />
      <Checkbox aria-label="select" />
      <Tag role="button" tabIndex={0}>
        group
      </Tag>
      <ClientInboundChips ids={[1, 2]} inboundsById={INBOUNDS} protocolColors={{}} chipLimit={1} />
      <ClientTrafficCell up={1} down={2} total={10} enabled />
      <Dropdown trigger={['click']} menu={{ items: [{ key: 'edit', label: 'Edit client' }] }}>
        <Button>more</Button>
      </Dropdown>
    </div>
  );
}

function setup() {
  const onInfo = vi.fn();
  render(
    <ThemeProvider>
      <Row onInfo={onInfo} />
    </ThemeProvider>,
  );
  return onInfo;
}

describe('clients row click opens the client info', () => {
  it('opens the info for a click on the row itself', async () => {
    const onInfo = setup();
    await userEvent.click(screen.getByText('alice@example.test'));
    expect(onInfo).toHaveBeenCalledOnce();
  });

  it.each([
    ['a button', () => screen.getByRole('button', { name: 'edit' })],
    ['the enable switch', () => screen.getByRole('switch', { name: 'enabled' })],
    ['the select checkbox', () => screen.getByRole('checkbox', { name: 'select' })],
    ['a tag acting as a button', () => screen.getByRole('button', { name: 'group' })],
    ['the inbound overflow chip', () => screen.getByText('+1')],
    ['the traffic cell', () => document.querySelector<HTMLElement>('.client-traffic-cell')!],
  ])('leaves the click to %s', async (_name, target) => {
    const onInfo = setup();
    await userEvent.click(target());
    expect(onInfo).not.toHaveBeenCalled();
  });

  it('ignores clicks inside a popup portalled out of the row', async () => {
    const onInfo = setup();
    await userEvent.click(screen.getByRole('button', { name: 'more' }));
    await userEvent.click(await screen.findByText('Edit client'));
    expect(onInfo).not.toHaveBeenCalled();
  });

  it('keeps the row text selectable without opening the info', () => {
    const onInfo = setup();
    const email = screen.getByText('alice@example.test');
    document.getSelection()!.selectAllChildren(email);
    fireEvent.click(email);
    expect(onInfo).not.toHaveBeenCalled();
    document.getSelection()!.removeAllRanges();
  });
});
