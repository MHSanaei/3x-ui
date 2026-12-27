import { fireEvent, render, screen } from '@testing-library/react';
import { expect, it, vi } from 'vitest';

import { DiscordNotifications } from '@/components/ui/notifications/DiscordNotifications';
import { EmailNotifications } from '@/components/ui/notifications/EmailNotifications';
import { TelegramNotifications } from '@/components/ui/notifications/TelegramNotifications';
import { WechatNotifications } from '@/components/ui/notifications/WechatNotifications';
import { AllSetting } from '@/models/setting';

it.each([
  ['Telegram', TelegramNotifications, 'tgEnabledEvents'],
  ['email', EmailNotifications, 'smtpEnabledEvents'],
  ['Discord', DiscordNotifications, 'discordEnabledEvents'],
  ['WeChat', WechatNotifications, 'wechatEnabledEvents'],
] as const)('%s can subscribe to the client traffic alert', (_, Notifications, eventsKey) => {
  const updateSetting = vi.fn();
  render(
    <Notifications
      allSetting={new AllSetting({ [eventsKey]: 'cpu.high' })}
      updateSetting={updateSetting}
    />,
  );

  fireEvent.click(screen.getByRole('checkbox', { name: 'High traffic' }));

  expect(updateSetting).toHaveBeenCalledWith({ [eventsKey]: 'cpu.high,client.traffic.high' });
});

it.each([
  ['Telegram', TelegramNotifications, 'tgEnabledEvents'],
  ['email', EmailNotifications, 'smtpEnabledEvents'],
  ['Discord', DiscordNotifications, 'discordEnabledEvents'],
  ['WeChat', WechatNotifications, 'wechatEnabledEvents'],
] as const)('%s can subscribe to subscription leak alerts', (_, Notifications, eventsKey) => {
  const updateSetting = vi.fn();
  render(
    <Notifications
      allSetting={new AllSetting({ [eventsKey]: 'cpu.high' })}
      updateSetting={updateSetting}
    />,
  );

  fireEvent.click(screen.getByRole('checkbox', { name: 'Suspected subscription sharing' }));

  expect(updateSetting).toHaveBeenCalledWith({
    [eventsKey]: 'cpu.high,sub.leak.detected',
  });
});

it('edits the limit and the window every notifier shares', () => {
  const updateSetting = vi.fn();
  render(
    <EmailNotifications
      allSetting={new AllSetting({ smtpEnabledEvents: 'client.traffic.high' })}
      updateSetting={updateSetting}
    />,
  );
  const limit = screen.getByRole('spinbutton', { name: 'High traffic (MB)' });
  const minutes = screen.getByRole('spinbutton', { name: 'High traffic (Minute)' });
  expect([limit, minutes].map((input) => (input as HTMLInputElement).value)).toEqual([
    '5000',
    '30',
  ]);

  fireEvent.change(limit, { target: { value: '420' } });
  expect(updateSetting).toHaveBeenLastCalledWith({ clientTrafficAlertMB: 420 });
  fireEvent.change(minutes, { target: { value: '1' } });
  expect(updateSetting).toHaveBeenLastCalledWith({ clientTrafficAlertMinutes: 1 });

  fireEvent.change(limit, { target: { value: '' } });
  expect(updateSetting).toHaveBeenCalledTimes(2);
});

it.each([
  ['Telegram', TelegramNotifications, 'tgEnabledEvents'],
  ['email', EmailNotifications, 'smtpEnabledEvents'],
  ['Discord', DiscordNotifications, 'discordEnabledEvents'],
  ['WeChat', WechatNotifications, 'wechatEnabledEvents'],
] as const)(
  '%s keeps node traffic and reachability alerts independent',
  (_, Notifications, key) => {
    const updateSetting = vi.fn();
    render(
      <Notifications
        allSetting={new AllSetting({ [key]: 'node.down,node.traffic.failed' })}
        updateSetting={updateSetting}
      />,
    );
    fireEvent.click(screen.getByRole('checkbox', { name: 'Transfer check failed' }));
    expect(updateSetting).toHaveBeenLastCalledWith({ [key]: 'node.down' });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Transfer check recovered' }));
    expect(updateSetting).toHaveBeenLastCalledWith({
      [key]: 'node.down,node.traffic.failed,node.traffic.recovered',
    });
  },
);
