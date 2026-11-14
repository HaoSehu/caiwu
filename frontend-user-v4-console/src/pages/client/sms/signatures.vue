<template>
  <section class="sms-signatures">
    <header class="sms-signatures__head">
      <div>
        <h1 class="sms-signatures__title">短信签名</h1>
        <p class="sms-signatures__desc">
          签名需审核通过且已同步到上游后才能发送。审核中或未同步的签名不会出现在发送表单里。
        </p>
      </div>
      <t-button theme="primary" @click="openCreate">新增签名</t-button>
    </header>

    <data-state
      :loading="signaturesLoading"
      :error="!signaturesLoading && Boolean(signaturesError)"
      :error-text="signaturesError"
      :empty="!signaturesLoading && !signaturesError && signatures.length === 0"
      description="尚未申请签名"
      @retry="() => loadSignatures()"
    >
      <template #empty-action>
        <t-button theme="primary" @click="openCreate">申请第一个签名</t-button>
      </template>

      <table class="sms-table" aria-label="短信签名列表">
        <thead>
          <tr>
            <th scope="col">签名</th>
            <th scope="col">状态</th>
            <th scope="col">可发送</th>
            <th scope="col">使用次数</th>
            <th scope="col">提交时间</th>
            <th scope="col">审核时间</th>
            <th scope="col">操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in signatures" :key="row.id">
            <td>
              <strong>{{ row.name }}</strong>
              <t-tag v-if="row.is_default" size="small" variant="light" theme="primary">默认</t-tag>
              <p v-if="row.reject_reason" class="sms-reject">驳回原因：{{ row.reject_reason }}</p>
            </td>
            <td>
              <t-tag :theme="signatureTheme(row.status)" variant="light" size="small">{{ row.status_label }}</t-tag>
            </td>
            <td>{{ row.sendable ? '是' : '否' }}</td>
            <td>{{ row.usage_count }}</td>
            <td>{{ row.submitted_at || '--' }}</td>
            <td>{{ row.reviewed_at || '--' }}</td>
            <td class="sms-actions">
              <t-button v-if="canSubmit(row)" variant="text" size="small" @click="submitSignature(row)">
                提交审核
              </t-button>
              <t-button v-if="canEdit(row)" variant="text" size="small" @click="openEdit(row)">编辑</t-button>
              <t-button v-if="canOffline(row)" variant="text" size="small" @click="offlineSignature(row)">
                下线
              </t-button>
              <t-button v-if="canDelete(row)" variant="text" size="small" theme="danger" @click="removeSignature(row)">
                删除
              </t-button>
            </td>
          </tr>
        </tbody>
      </table>
    </data-state>

    <t-dialog
      v-model:visible="dialogVisible"
      :header="editing ? '编辑签名' : '新增签名'"
      :confirm-btn="{ content: editing ? '保存' : '创建并提交审核', loading: saving }"
      @confirm="saveSignature"
    >
      <t-form label-align="top">
        <t-form-item label="签名名称" help="2–32 个字符，需与业务主体一致，审核通过后不可随意变更。">
          <t-input v-model="form.name" :maxlength="32" placeholder="例如：创欧云" />
        </t-form-item>
        <t-form-item label="备注">
          <t-input v-model="form.remark" :maxlength="255" placeholder="选填，便于内部识别" />
        </t-form-item>
        <t-form-item v-if="!editing" label="创建后立即提交审核">
          <t-switch v-model="form.submit_now" />
        </t-form-item>
      </t-form>
    </t-dialog>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { onMounted, reactive, ref } from 'vue';

import smsApi from '@/api/domains/sms';
import { useSmsCenter } from '@/domains/sms/useSmsCenter';
import type { SmsSignatureRecord } from '@/types/sms';

const { signatures, signaturesLoading, signaturesError, loadSignatures } = useSmsCenter();

const dialogVisible = ref(false);
const editing = ref<SmsSignatureRecord | null>(null);
const saving = ref(false);
const form = reactive({ name: '', remark: '', submit_now: true });

function openCreate(): void {
  editing.value = null;
  form.name = '';
  form.remark = '';
  form.submit_now = true;
  dialogVisible.value = true;
}

function openEdit(row: SmsSignatureRecord): void {
  editing.value = row;
  form.name = row.name;
  form.remark = row.remark;
  form.submit_now = false;
  dialogVisible.value = true;
}

async function saveSignature(): Promise<void> {
  const name = form.name.trim();

  if (name.length < 2) {
    MessagePlugin.warning('签名名称至少 2 个字符');
    return;
  }

  saving.value = true;
  try {
    if (editing.value) {
      await smsApi.updateSignature(editing.value.id, { name, remark: form.remark.trim() });
      MessagePlugin.success('签名已更新');
    } else {
      await smsApi.createSignature({
        name,
        remark: form.remark.trim(),
        submit_now: form.submit_now,
      });
      MessagePlugin.success('签名已创建');
    }

    dialogVisible.value = false;
    await loadSignatures();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '保存失败'));
  } finally {
    saving.value = false;
  }
}

async function submitSignature(row: SmsSignatureRecord): Promise<void> {
  try {
    await smsApi.submitSignature(row.id);
    MessagePlugin.success('已提交审核');
    await loadSignatures();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '提交失败'));
  }
}

async function offlineSignature(row: SmsSignatureRecord): Promise<void> {
  try {
    await smsApi.offlineSignature(row.id);
    MessagePlugin.success('签名已下线');
    await loadSignatures();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '下线失败'));
  }
}

async function removeSignature(row: SmsSignatureRecord): Promise<void> {
  try {
    await smsApi.deleteSignature(row.id);
    MessagePlugin.success('签名已删除');
    await loadSignatures();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '删除失败'));
  }
}

function signatureTheme(status: string): 'success' | 'warning' | 'danger' | 'default' {
  if (status === 'approved') return 'success';
  if (status === 'pending') return 'warning';
  if (status === 'rejected') return 'danger';

  return 'default';
}

function canSubmit(row: SmsSignatureRecord): boolean {
  return row.status === 'draft' || row.status === 'rejected';
}

function canEdit(row: SmsSignatureRecord): boolean {
  return row.status !== 'approved';
}

function canOffline(row: SmsSignatureRecord): boolean {
  return row.status === 'approved' || row.status === 'pending';
}

function canDelete(row: SmsSignatureRecord): boolean {
  // 审核中的签名不能删除：删掉会让上游审核结果无处落地
  return row.status !== 'pending';
}

onMounted(() => {
  void loadSignatures();
});
</script>
<style scoped lang="less">
.sms-signatures {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-signatures__head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
}

.sms-signatures__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-signatures__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--td-font-size-body-small);

  th,
  td {
    padding: var(--td-comp-margin-s) var(--td-comp-margin-s);
    border-bottom: thin solid var(--td-component-stroke);
    text-align: left;
    vertical-align: top;
  }

  th {
    color: var(--td-text-color-secondary);
    font-weight: 500;
  }
}

.sms-actions {
  white-space: nowrap;
}

.sms-reject {
  margin: 0.25rem 0 0;
  color: var(--td-error-color);
  font-size: var(--td-font-size-body-small);
}

@media (max-width: @screen-lg-rem) {
  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
