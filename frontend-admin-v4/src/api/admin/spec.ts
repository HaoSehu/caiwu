import type { CpuModelGroupRecord, InstanceSpecRecord } from './types';

// Go 契约无实例规格目录端点：空列表 / 显式拒绝。
export const instanceSpecCatalogApi = {
  list: (_params?: Record<string, unknown>) => Promise.resolve({ list: [] as InstanceSpecRecord[] }),
  save: (_data: { list: InstanceSpecRecord[] }) =>
    Promise.reject<{ list?: InstanceSpecRecord[] }>(new Error('Go 未提供实例规格目录保存端点')),
};

// Go 契约无 CPU 型号目录端点：空列表 / 显式拒绝。
export const cpuModelCatalogApi = {
  list: () => Promise.resolve({ list: [] as CpuModelGroupRecord[] }),
  save: (_data: { list: CpuModelGroupRecord[] }) =>
    Promise.reject<{ list?: CpuModelGroupRecord[] }>(new Error('Go 未提供 CPU 型号目录保存端点')),
};
