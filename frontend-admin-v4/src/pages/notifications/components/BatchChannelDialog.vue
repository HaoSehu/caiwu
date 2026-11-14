<template>
  <a-modal
    :visible="visible"
    title="批量配置"
    :width="560"
    ok-text="确定"
    cancel-text="取消"
    :ok-loading="saving"
    :mask-closable="false"
    :on-before-ok="submit"
    @cancel="emit('close')"
  >
    <div class="batch-channel-dialog">
      <a-alert type="info" class="batch-alert">
        批量配置只修改所选消息在指定渠道的启用状态，不会改动各消息的模板正文与变量。
      </a-alert>

      <a-form :model="{ channel, state }" layout="vertical">
        <a-form-item label="消息渠道" :extra="channelHelp">
          <a-select v-model="channel" :disabled="!channelOptions.length" @change="handleChannelChange">
            <a-option
              v-for="item in channelOptions"
              :key="item.value"
              :label="item.label"
              :value="item.value"
              :disabled="!item.count"
            />
          </a-select>
        </a-form-item>

        <a-form-item label="适用消息" :extra="`已选 ${selectedCodes.length} / ${applicableRows.length} 条`">
          <div class="batch-message-picker">
            <div class="batch-select-all">
              <a-checkbox
                :model-value="allSelected"
                :indeterminate="someSelected"
                :disabled="!applicableRows.length"
                @change="(checked: unknown) => toggleAll(Boolean(checked))"
              >
                全部适用消息（{{ applicableRows.length }}）
              </a-checkbox>
            </div>
            <div class="batch-message-list">
              <a-checkbox
                v-for="item in applicableRows"
                :key="item.code"
                class="batch-message-item"
                :model-value="selectedCodes.includes(item.code)"
                @change="(checked: unknown) => toggleOne(item.code, Boolean(checked))"
              >
                <span class="batch-message-name">{{ item.name }}</span>
                <a-tag size="small">{{ item.code }}</a-tag>
              </a-checkbox>
              <a-empty v-if="!applicableRows.length" description="当前渠道没有可批量修改的消息" />
            </div>
          </div>
        </a-form-item>

        <a-form-item label="启用状态">
          <a-radio-group v-model="state" type="button">
            <a-radio value="keep">保持原状态</a-radio>
            <a-radio value="enable">启用</a-radio>
            <a-radio value="disable">禁用</a-radio>
          </a-radio-group>
        </a-form-item>
      </a-form>

      <p class="batch-footnote">将修改 {{ selectedCodes.length }} 条消息的{{ channelLabel }}配置。</p>
    </div>
  </a-modal>
</template>
<script setup lang="ts">
import { Message } from '@arco-design/web-vue';
import { computed, ref, watch } from 'vue';

import { adminApi } from '@/api/admin';
import { errorMessage } from '@/utils/userMessage';

type TemplateAudience = 'customer' | 'admin';
type TemplateChannel = 'email' | 'sms';

interface MessageSceneRow {
  code: string;
  name: string;
  description: string;
  revision: number;
  channels: Record<string, boolean>;
  /** 该场景实际挂载了模板、且未被插件锁定的渠道；不在其中的渠道批量开启也不会生效 */
  sendable_channels: string[];
}

const props = defineProps<{
  visible: boolean;
  rows: MessageSceneRow[];
  audience: TemplateAudience;
}>();

const emit = defineEmits<{
  (e: 'close'): void;
  (e: 'saved'): void;
}>();

const channelOptions = computed(() =>
  (
    [
      { value: 'email' as const, label: '邮件' },
      { value: 'sms' as const, label: '短信' },
    ] as const
  ).map((item) => ({
    ...item,
    // 只统计「该渠道真的能发送」的场景：没有模板的渠道批量开启也不会生效
    count: props.rows.filter((row) => (row.sendable_channels || []).includes(item.value)).length,
  })),
);

const channel = ref<TemplateChannel>('email');
const state = ref<'keep' | 'enable' | 'disable'>('keep');
const selectedCodes = ref<string[]>([]);
const saving = ref(false);

const applicableRows = computed(() =>
  props.rows.filter((row) => (row.sendable_channels || []).includes(channel.value)),
);
const allSelected = computed(
  () => applicableRows.value.length > 0 && selectedCodes.value.length === applicableRows.value.length,
);
const someSelected = computed(
  () => selectedCodes.value.length > 0 && selectedCodes.value.length < applicableRows.value.length,
);
const channelLabel = computed(() => channelOptions.value.find((item) => item.value === channel.value)?.label || '');
const channelHelp = computed(() =>
  applicableRows.value.length ? '' : '当前渠道没有可批量修改的消息，请切换到其他渠道。',
);

function handleChannelChange(value: unknown) {
  const next = value === 'sms' ? 'sms' : 'email';
  channel.value = next;
  selectedCodes.value = [];
}

function toggleAll(checked: boolean) {
  selectedCodes.value = checked ? applicableRows.value.map((row) => row.code) : [];
}

function toggleOne(code: string, checked: boolean) {
  selectedCodes.value = checked
    ? Array.from(new Set([...selectedCodes.value, code]))
    : selectedCodes.value.filter((item) => item !== code);
}

/**
 * 作为 a-modal 的 on-before-ok：返回 true 才关闭弹窗。
 * 未选消息、未选启用状态或接口失败时返回 false，弹窗保持打开，选择不丢。
 */
async function submit(): Promise<boolean> {
  if (!selectedCodes.value.length) {
    Message.warning('请至少选择一条消息');
    return false;
  }
  if (state.value === 'keep') {
    Message.warning('请选择启用状态');
    return false;
  }

  saving.value = true;
  try {
    const selected = props.rows.filter((row) => selectedCodes.value.includes(row.code));
    await adminApi.settings.batchMessageScenes({
      audience: props.audience,
      channel: channel.value,
      enabled: state.value === 'enable',
      items: selected.map((row) => ({ code: row.code, revision: row.revision })),
    });
    Message.success(`已配置 ${selected.length} 条消息`);
    emit('saved');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '批量配置失败'));
    return false;
  } finally {
    saving.value = false;
  }
}

watch(
  () => props.visible,
  (visible) => {
    if (!visible) return;
    const first = channelOptions.value.find((item) => item.count > 0);
    channel.value = first?.value ?? 'email';
    state.value = 'keep';
    selectedCodes.value = [];
  },
  { immediate: true },
);
</script>
