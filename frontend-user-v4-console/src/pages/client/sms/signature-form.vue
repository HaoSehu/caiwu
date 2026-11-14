<template>
  <section class="sms-signature-form">
    <div class="sms-signature-form__toolbar">
      <t-button variant="text" @click="goBack">
        <template #icon><chevron-left-icon /></template>
        返回签名管理
      </t-button>
      <h1 class="sms-signature-form__title">{{ isEditing ? '编辑短信签名' : '新增短信签名' }}</h1>
    </div>

    <data-state
      :loading="loading"
      :error="!loading && Boolean(loadError)"
      :error-text="loadError"
      :empty="!loading && !loadError && isEditing && !detailReady"
      description="签名不存在或已被删除"
      @retry="loadDetail"
    >
      <template #empty-action>
        <t-button theme="primary" @click="goBack">返回签名管理</t-button>
      </template>

      <p class="sms-signature-form__notice">
        签名提交后需通过平台审核；需要运营商报备的签名还要运营商审核通过才能用于发送。
      </p>

      <t-form label-align="top" class="sms-signature-form__body">
        <t-form-item label="短信通道" required-mark help="个人签名需与实名姓名一致。">
          <t-select v-model="form.channel_type" :options="channelTypeOptions" placeholder="请选择短信通道" />
        </t-form-item>

        <t-form-item label="签名名称" required-mark help="2–20 个字符，建议与实名认证主体保持一致">
          <t-input v-model="form.name" :maxlength="20" placeholder="例如：某某科技" />
        </t-form-item>

        <t-form-item label="签名类型" required-mark>
          <t-select v-model="form.sign_type" :options="signTypeOptions" placeholder="请选择签名类型" />
        </t-form-item>

        <t-form-item label="申请说明" required-mark help="2–255 个字符，会作为运营商报备的用途说明，请写清具体场景。">
          <t-textarea
            v-model="form.remark"
            :maxlength="255"
            :autosize="{ minRows: 4, maxRows: 8 }"
            placeholder="请说明签名用途，例如：用于登录验证码短信"
          />
        </t-form-item>

        <div class="sms-signature-form__actions">
          <t-button theme="primary" :loading="saving" @click="save">提交审核</t-button>
          <t-button variant="outline" :disabled="saving" @click="goBack">取消</t-button>
        </div>
      </t-form>
    </data-state>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { ChevronLeftIcon } from 'tdesign-icons-vue-next';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import smsApi from '@/api/domains/sms';

const route = useRoute();
const router = useRouter();

const signatureId = computed(() => {
  const raw = route.params.id;
  const value = Array.isArray(raw) ? raw[0] : raw;

  return value ? String(value) : '';
});
const isEditing = computed(() => signatureId.value !== '');

const loading = ref(false);
const loadError = ref('');
const detailReady = ref(false);
const saving = ref(false);

const form = reactive({ name: '', channel_type: '', sign_type: '', remark: '' });

const channelTypeOptions = computed(() => {
  // 业务侧目前只开个人签名：新建时不再提供「企业」。
  // 历史企业签名仍可能被打开编辑，保留该项以免下拉回显成空白。
  const options = [{ label: '个人', value: 'personal' }];
  if (form.channel_type === 'enterprise') {
    options.push({ label: '企业', value: 'enterprise' });
  }

  return options;
});

const signTypeOptions = [
  { label: 'APP', value: 'app' },
  { label: '网站', value: 'website' },
  { label: '其他', value: 'other' },
];

function goBack(): void {
  void router.push('/client/sms/signatures');
}

async function loadDetail(): Promise<void> {
  if (!isEditing.value) {
    detailReady.value = true;
    return;
  }

  loading.value = true;
  loadError.value = '';
  try {
    const res = await smsApi.signature(signatureId.value);
    const row = res.data;
    form.name = row?.name ?? '';
    form.channel_type = row?.channel_type ?? '';
    form.sign_type = row?.sign_type ?? '';
    form.remark = row?.remark ?? '';
    detailReady.value = true;
  } catch (error) {
    loadError.value = String((error as Error)?.message || '加载签名失败');
    detailReady.value = false;
  } finally {
    loading.value = false;
  }
}

function validate(): boolean {
  const name = form.name.trim();

  if (!form.channel_type) {
    MessagePlugin.warning('请选择短信通道');
    return false;
  }

  if (name.length < 2 || name.length > 20) {
    MessagePlugin.warning('签名名称需为 2–20 个字符');
    return false;
  }

  if (!form.sign_type) {
    MessagePlugin.warning('请选择签名类型');
    return false;
  }

  if (form.remark.trim().length < 2) {
    MessagePlugin.warning('请填写申请说明（至少 2 个字符）');
    return false;
  }

  return true;
}

async function save(): Promise<void> {
  if (saving.value || !validate()) return;

  const payload = {
    name: form.name.trim(),
    channel_type: form.channel_type,
    sign_type: form.sign_type,
    remark: form.remark.trim(),
  };

  saving.value = true;
  try {
    if (!isEditing.value) {
      // 新增即提交审核：表单只有一个主动作，避免用户建了草稿却以为已经在审核
      await smsApi.createSignature({ ...payload, submit_now: true });
      MessagePlugin.success('签名已提交，等待审核');
    } else {
      const res = await smsApi.updateSignature(signatureId.value, payload);
      // 改名/改通道/改类型会把状态打回 pending；仍是草稿或已驳回时再补一次提交
      const status = res.data?.status;
      if (status === 'draft' || status === 'rejected') {
        await smsApi.submitSignature(signatureId.value);
      }
      MessagePlugin.success('签名已更新并提交审核');
    }

    goBack();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '提交失败'));
  } finally {
    saving.value = false;
  }
}

onMounted(() => {
  void loadDetail();
});
</script>
<style scoped lang="less">
.sms-signature-form {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
  max-width: 47.5rem;
}

.sms-signature-form__toolbar {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-s);
}

.sms-signature-form__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-signature-form__notice {
  margin: 0;
  padding: var(--td-comp-paddingTB-m) var(--td-comp-paddingLR-l);
  border-radius: var(--td-radius-medium);
  background: var(--td-bg-color-container-hover);
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-signature-form__body {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xs);
}

.sms-signature-form__actions {
  display: flex;
  gap: var(--td-comp-margin-s);
  margin-top: var(--td-comp-margin-m);
}
</style>
