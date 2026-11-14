import { DialogPlugin } from 'tdesign-vue-next/es/dialog/plugin';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';

import servicesApi from '@/api/domains/services';
import type { ConsoleRuntimeInfo, ConsoleServiceDetail } from '@/types/client';
import { getErrorMessage } from '@/utils/error';

import { mergeConsoleDetail, normalizeConsoleDetail } from './useConsoleCore';

export const POWER_LABELS: Record<string, string> = {
  on: '开机',
  off: '关机',
  reboot: '重启',
  hard_off: '强制关机',
  hard_reboot: '强制重启',
};

export const OPTIMISTIC_POWER_DETAIL: Record<string, { runtime: ConsoleRuntimeInfo }> = {
  on: { runtime: { power_state: 'starting', power_label: '开机中', description: '开机中' } },
  off: { runtime: { power_state: 'stopping', power_label: '关机中', description: '关机中' } },
  hard_off: { runtime: { power_state: 'stopping', power_label: '关机中', description: '关机中' } },
  reboot: { runtime: { power_state: 'rebooting', power_label: '重启中', description: '重启中' } },
  hard_reboot: { runtime: { power_state: 'rebooting', power_label: '重启中', description: '重启中' } },
};

export interface UseConsolePowerOptions {
  serviceId: { value: number };
  detail: { value: ConsoleServiceDetail };
  powerLoading: { value: boolean };
  setOperationStatus: (type: string, label: string) => void;
  clearOperationStatus: (type?: string) => void;
  loadRemoteStatus: (silent: boolean) => Promise<void>;
  clearStatusSyncTimer: () => void;
  scheduleStatusSync: (callback: () => void, delay: number) => void;
}

export function useConsolePower(options: UseConsolePowerOptions) {
  const {
    serviceId,
    detail,
    powerLoading,
    setOperationStatus,
    clearOperationStatus,
    loadRemoteStatus,
    clearStatusSyncTimer,
    scheduleStatusSync,
  } = options;

  function handlePowerAction(action: string) {
    const label = POWER_LABELS[action] || action;
    const dialog = DialogPlugin.confirm({
      header: `${label}`,
      body: `确认对实例 ${detail.value.name || `#${serviceId.value}`} 执行“${label}”操作吗？`,
      confirmBtn: '确定',
      cancelBtn: '取消',
      theme: ['hard_off', 'hard_reboot'].includes(action) ? 'danger' : 'warning',
      async onConfirm() {
        dialog.setConfirmLoading(true);
        const previousDetail = normalizeConsoleDetail(detail.value);
        const optimisticPatch = OPTIMISTIC_POWER_DETAIL[action];
        if (optimisticPatch) {
          detail.value = mergeConsoleDetail(detail.value, optimisticPatch);
          setOperationStatus('power', String(optimisticPatch.runtime.power_label || `${label}中`));
        } else {
          setOperationStatus('power', `${label}中`);
        }
        powerLoading.value = true;
        try {
          const res = await servicesApi.servicePower(serviceId.value, { action });
          const payload = res.data || {};
          MessagePlugin.success(payload.message || `${label}指令已下发`);
          dialog.hide();
          clearStatusSyncTimer();
          scheduleStatusSync(() => loadRemoteStatus(true), 1500);
        } catch (error: unknown) {
          detail.value = previousDetail;
          clearOperationStatus('power');
          MessagePlugin.error(getErrorMessage(error, `${label}失败`));
        } finally {
          powerLoading.value = false;
          dialog.setConfirmLoading(false);
        }
      },
    });
  }

  return {
    handlePowerAction,
    POWER_LABELS,
    OPTIMISTIC_POWER_DETAIL,
  };
}

export interface UseConsoleAutoRenewOptions {
  serviceId: { value: number };
  detail: { value: ConsoleServiceDetail };
  autoRenewLoading: { value: boolean };
  mergeDetail: (patch: Partial<ConsoleServiceDetail>) => void;
}

export function useConsoleAutoRenew(options: UseConsoleAutoRenewOptions) {
  const { serviceId, autoRenewLoading, mergeDetail } = options;

  async function handleToggleAutoRenew(value: boolean) {
    autoRenewLoading.value = true;
    try {
      await servicesApi.updateAutoRenew(serviceId.value, { auto_renew: value ? 1 : 0 });
      mergeDetail({ auto_renew: value ? 1 : 0 });
      MessagePlugin.success(`自动续费已${value ? '开启' : '关闭'}`);
    } catch (error: unknown) {
      MessagePlugin.error(getErrorMessage(error, '自动续费更新失败'));
    } finally {
      autoRenewLoading.value = false;
    }
  }

  return {
    handleToggleAutoRenew,
  };
}
