<template>
  <section class="sms-template-form">
    <div class="sms-template-form__toolbar">
      <t-button variant="text" @click="goBack">
        <template #icon><chevron-left-icon /></template>
        返回模板管理
      </t-button>
      <h1 class="sms-template-form__title">{{ isEditing ? '编辑短信模板' : '新增短信模板' }}</h1>
    </div>

    <data-state
      :loading="loading"
      :error="!loading && Boolean(loadError)"
      :error-text="loadError"
      :empty="!loading && !loadError && isEditing && !detailReady"
      description="模板不存在或已被删除"
      @retry="loadDetail"
    >
      <template #empty-action>
        <t-button theme="primary" @click="goBack">返回模板管理</t-button>
      </template>

      <p class="sms-template-form__notice">
        模板提交后需通过平台审核；需要运营商报备的模板还要运营商审核通过才能用于发送。
      </p>

      <t-form label-align="top" class="sms-template-form__body">
        <t-form-item v-if="isEditing" label="模板 ID" help="发送时用它引用模板；模板 ID 由系统分配，不可修改。">
          <t-input :model-value="templateId" disabled />
        </t-form-item>

        <t-form-item label="模板名称" required-mark help="2–32 个字符，建议写清用途，例如「登录验证码」。">
          <t-input v-model="form.name" :maxlength="32" placeholder="例如：登录验证码" />
        </t-form-item>

        <t-form-item label="使用场景" required-mark>
          <t-select v-model="form.scene" :options="sceneOptions" placeholder="请选择使用场景" />
        </t-form-item>

        <t-form-item label="模板正文" required-mark help="变量用 ${变量名}，例如：您的验证码是 ${code}，5 分钟内有效。">
          <t-textarea
            v-model="form.content"
            :maxlength="1000"
            :autosize="{ minRows: 4, maxRows: 8 }"
            placeholder="请填写模板正文，例如：您的验证码是 ${code}，5 分钟内有效。"
          />
        </t-form-item>

        <t-form-item label="申请说明" help="选填，说明用途与使用场景，供审核参考。">
          <t-textarea
            v-model="form.remark"
            :maxlength="255"
            :autosize="{ minRows: 2, maxRows: 4 }"
            placeholder="例如：用于官网登录验证码下发"
          />
        </t-form-item>

        <div class="sms-template-form__actions">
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

const templateId = computed(() => {
  const raw = route.params.id;
  const value = Array.isArray(raw) ? raw[0] : raw;

  return value ? String(value) : '';
});
const isEditing = computed(() => templateId.value !== '');

const loading = ref(false);
const loadError = ref('');
const detailReady = ref(false);
const saving = ref(false);

const form = reactive({ name: '', scene: 'verify', content: '', remark: '' });

const sceneOptions = [
  { label: '验证码', value: 'verify' },
  { label: '通知', value: 'notify' },
  { label: '营销', value: 'marketing' },
];

function goBack(): void {
  void router.push('/client/sms/templates');
}

async function loadDetail(): Promise<void> {
  if (!isEditing.value) {
    detailReady.value = true;
    return;
  }

  loading.value = true;
  loadError.value = '';
  try {
    const res = await smsApi.template(templateId.value);
    const row = res.data;
    form.name = row?.name ?? '';
    form.scene = row?.scene ?? 'verify';
    form.content = row?.content ?? '';
    form.remark = row?.remark ?? '';
    detailReady.value = true;
  } catch (error) {
    loadError.value = String((error as Error)?.message || '加载模板失败');
    detailReady.value = false;
  } finally {
    loading.value = false;
  }
}

function validate(): boolean {
  const name = form.name.trim();

  if (name.length < 2 || name.length > 32) {
    MessagePlugin.warning('模板名称需为 2–32 个字符');
    return false;
  }

  if (!form.scene) {
    MessagePlugin.warning('请选择使用场景');
    return false;
  }

  if (form.content.trim() === '') {
    MessagePlugin.warning('请填写模板正文');
    return false;
  }

  return true;
}

async function save(): Promise<void> {
  if (saving.value || !validate()) return;

  const payload = {
    name: form.name.trim(),
    scene: form.scene,
    content: form.content.trim(),
    remark: form.remark.trim(),
  };

  saving.value = true;
  try {
    if (!isEditing.value) {
      // 新增即提交审核：表单只有一个主动作，避免用户建了草稿却以为已经在审核
      await smsApi.createTemplate({ ...payload, submit_now: true });
      MessagePlugin.success('模板已提交，等待审核');
    } else {
      // 改内容后服务端会直接重新提审运营商，这里不再补发提交请求
      await smsApi.updateTemplate(templateId.value, payload);
      MessagePlugin.success('模板已更新并提交审核');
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
.sms-template-form {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
  max-width: 47.5rem;
}

.sms-template-form__toolbar {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-s);
}

.sms-template-form__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-template-form__notice {
  margin: 0;
  padding: var(--td-comp-paddingTB-m) var(--td-comp-paddingLR-l);
  border-radius: var(--td-radius-medium);
  background: var(--td-bg-color-container-hover);
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-template-form__body {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xs);
}

.sms-template-form__actions {
  display: flex;
  gap: var(--td-comp-margin-s);
  margin-top: var(--td-comp-margin-m);
}
</style>
