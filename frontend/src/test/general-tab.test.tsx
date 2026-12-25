import { act, fireEvent, screen } from '@testing-library/react';
import i18next from 'i18next';
import { MemoryRouter } from 'react-router';
import { describe, expect, it, vi } from 'vitest';

import zhCN from '../../../internal/web/translation/zh-CN.json';
import { AllSetting } from '@/models/setting';
import GeneralTab from '@/pages/settings/GeneralTab';
import { AllSettingFieldsSchema } from '@/schemas/setting';
import { renderWithProviders } from './test-utils';

// Mounting fetches inbound options with no visible change; settle it inside act().
async function renderGeneralTab(
  updateSetting: (patch: Partial<AllSetting>) => void,
  setting = new AllSetting({ pageSize: 25 }),
) {
  renderWithProviders(
    <MemoryRouter initialEntries={['/settings']}>
      <GeneralTab allSetting={setting} updateSetting={updateSetting} />
    </MemoryRouter>,
  );
  await act(async () => {});
}

describe('GeneralTab', () => {
  it('keeps the stored page size when the field is cleared', async () => {
    const updateSetting = vi.fn();

    await renderGeneralTab(updateSetting);

    const pageSizeInput = screen.getByDisplayValue('25');
    fireEvent.change(pageSizeInput, { target: { value: '' } });
    fireEvent.blur(pageSizeInput);

    expect(updateSetting).not.toHaveBeenCalled();
    expect((pageSizeInput as HTMLInputElement).value).toBe('25');
  });

  it('forwards typed page sizes unchanged, zero included', async () => {
    const updateSetting = vi.fn();

    await renderGeneralTab(updateSetting);

    fireEvent.change(screen.getByDisplayValue('25'), { target: { value: '0' } });

    expect(updateSetting).toHaveBeenCalledWith({ pageSize: 0 });
  });

  it('edits the PostgreSQL maintenance switch and local schedule time', async () => {
    const updateSetting = vi.fn();
    const setting = new AllSetting({
      pageSize: 25,
      postgresAutoMaintenanceEnabled: true,
      postgresAutoMaintenanceTime: '03:00',
      postgresAutoMaintenanceStatus: 'recovery_required',
    });

    await renderGeneralTab(updateSetting, setting);

    expect(screen.getByText('Recovery required').textContent).toBe('Recovery required');
    fireEvent.change(screen.getByLabelText('Maintenance time'), { target: { value: '04:30' } });
    expect(updateSetting).toHaveBeenCalledWith({ postgresAutoMaintenanceTime: '04:30' });
    fireEvent.click(screen.getByRole('switch', { name: 'PostgreSQL Maintenance' }));
    expect(updateSetting).toHaveBeenCalledWith({ postgresAutoMaintenanceEnabled: false });
  });

  it('shows the SSH menu setup hint when PostgreSQL maintenance is not configured', async () => {
    const updateSetting = vi.fn();
    const setting = new AllSetting({
      pageSize: 25,
      postgresAutoMaintenanceEnabled: true,
      postgresAutoMaintenanceTime: '03:00',
      postgresAutoMaintenanceStatus: 'not_configured',
    });

    await renderGeneralTab(updateSetting, setting);

    expect(screen.getByText('Not configured').textContent).toBe('Not configured');
    expect(
      screen.getByText(/sudo x-ui.*PostgreSQL Management.*Setup & Enable Automatic Maintenance/i)
        .textContent,
    ).toContain('sudo x-ui');
  });

  it('renders the localized PostgreSQL maintenance controls and validation message in zh-CN', async () => {
    if (!i18next.hasResourceBundle('zh-CN', 'translation')) {
      i18next.addResourceBundle('zh-CN', 'translation', zhCN, true, true);
    }
    await act(async () => {
      await i18next.changeLanguage('zh-CN');
    });
    try {
      const updateSetting = vi.fn();
      const setting = new AllSetting({
        pageSize: 25,
        postgresAutoMaintenanceEnabled: true,
        postgresAutoMaintenanceTime: '03:00',
        postgresAutoMaintenanceStatus: 'recovery_required',
      });
      const maintenance = zhCN.pages.settings.postgresMaintenance;

      await renderGeneralTab(updateSetting, setting);

      expect(screen.getByText('PostgreSQL 维护').textContent).toBe('PostgreSQL 维护');
      expect(screen.getByText(maintenance.descriptionText).textContent).toBe(
        maintenance.descriptionText,
      );
      expect(screen.getByText(maintenance.timeDesc).textContent).toBe(maintenance.timeDesc);
      expect(screen.getByText('需要恢复').textContent).toBe('需要恢复');
      fireEvent.change(screen.getByLabelText('维护时间'), { target: { value: '04:30' } });
      expect(updateSetting).toHaveBeenCalledWith({ postgresAutoMaintenanceTime: '04:30' });
      fireEvent.click(screen.getByRole('switch', { name: 'PostgreSQL 维护' }));
      expect(updateSetting).toHaveBeenCalledWith({ postgresAutoMaintenanceEnabled: false });

      const invalid = AllSettingFieldsSchema.safeParse({ postgresAutoMaintenanceTime: '25:99' });
      expect(invalid.success).toBe(false);
      if (!invalid.success) {
        expect(invalid.error.issues[0].message).toBe(
          'pages.settings.postgresMaintenanceInvalidTime',
        );
        expect(i18next.t(invalid.error.issues[0].message)).toBe(
          '请输入 24 小时制的 HH:mm 格式维护时间。',
        );
      }
    } finally {
      await act(async () => {
        await i18next.changeLanguage('en-US');
      });
    }
  });

  it('shows the localized desired-state description and setup hint in zh-CN when not configured', async () => {
    if (!i18next.hasResourceBundle('zh-CN', 'translation')) {
      i18next.addResourceBundle('zh-CN', 'translation', zhCN, true, true);
    }
    await act(async () => {
      await i18next.changeLanguage('zh-CN');
    });
    try {
      const updateSetting = vi.fn();
      const setting = new AllSetting({
        pageSize: 25,
        postgresAutoMaintenanceEnabled: true,
        postgresAutoMaintenanceTime: '03:00',
        postgresAutoMaintenanceStatus: 'not_configured',
      });
      const description =
        '开关设置期望状态，状态徽标显示经验证的主机就绪状态。仅当 public.clients 超过所有膨胀阈值且主机安全检查通过时，才按服务器本地时区运行。';
      const setupHint =
        '要配置并登记此主机，请运行 sudo x-ui -> PostgreSQL Management -> Setup & Enable Automatic Maintenance。';

      await renderGeneralTab(updateSetting, setting);

      expect(screen.getByText('未配置').textContent).toBe('未配置');
      expect(screen.getByText(`${description} ${setupHint}`).textContent).toBe(
        `${description} ${setupHint}`,
      );
    } finally {
      await act(async () => {
        await i18next.changeLanguage('en-US');
      });
    }
  });
});
