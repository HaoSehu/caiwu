import { useState } from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Alert,
  Button,
  Empty,
  Form,
  Input,
  Modal,
  Select,
  Space,
  Spin,
  Table,
  Tag,
} from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import {
  approveVerification,
  listVerifications,
  rejectVerification,
  runeLength,
  VERIFICATION_MESSAGE_MAX,
  VERIFICATION_STATUSES,
  type AdminVerification,
  type VerificationStatus,
} from '../api'

const FormItem = Form.Item

/** 每页条数：后端 admin 默认 20。 */
const PAGE_SIZE = 20

/**
 * 审核列表的状态 → 文案与颜色（词汇是 approved/rejected，不是 verified/failed）。
 *
 * Record 键覆盖后端全部可能输出；新增枚举时编译期失败，避免静默显示空白。
 */
const STATUS_META: Record<VerificationStatus, { label: string; color: string }> = {
  none: { label: '未提交', color: 'gray' },
  pending: { label: '待审核', color: 'orange' },
  approved: { label: '已通过', color: 'green' },
  rejected: { label: '已驳回', color: 'red' },
  unknown: { label: '未知', color: 'gray' },
}

/** 筛选项：none/unknown 不属于可查询的审核队列（后端白名单不收）。 */
const FILTER_OPTIONS: { label: string; value: VerificationStatus | 'all' }[] = [
  { label: '待审核', value: 'pending' },
  { label: '已通过', value: 'approved' },
  { label: '已驳回', value: 'rejected' },
  { label: '全部已提交', value: 'all' },
]

/**
 * 只有 pending 可以审核。
 *
 * 后端用 CAS 保证「只有 pending 能迁移」，前端禁用按钮只是少一次 422 往返；
 * 两处判定并存是刻意的——前端不能假设后端一定拦得住（例如页面停留很久后
 * 数据已过期），后端也不能假设前端一定拦得住。
 */
function canReview(status: VerificationStatus): boolean {
  return status === 'pending'
}

/** 表单值（驳回弹窗）。 */
interface RejectFormValues {
  message: string
}

/** 审核动作的弹窗目标：通过可省略理由，驳回必填。 */
type ReviewTarget =
  | { kind: 'approve'; row: AdminVerification }
  | { kind: 'reject'; row: AdminVerification }

const columnsBase: TableColumnProps<AdminVerification>[] = [
  { title: '会员 ID', dataIndex: 'id', width: 100 },
  { title: '用户名称', dataIndex: 'display_name' },
  { title: '手机号', dataIndex: 'phone_masked', width: 140, render: (_: unknown, row: AdminVerification) => row.phone_masked ?? '—' },
  { title: '实名姓名', dataIndex: 'real_name', width: 140 },
  {
    title: '证件号',
    dataIndex: 'id_card_masked',
    width: 180,
    // 后端恒为 null：证件号是密文且无解密设施。如实说明，不要让运营以为是加载失败
    render: (_: unknown, row: AdminVerification) =>
      row.id_card_masked ?? (
        <span style={{ color: 'var(--color-text-3)' }}>不可用（密文）</span>
      ),
  },
  {
    title: '状态',
    dataIndex: 'verification_status',
    width: 110,
    render: (_: unknown, row: AdminVerification) => {
      const meta = STATUS_META[row.verification_status]
      return <Tag color={meta.color}>{meta.label}</Tag>
    },
  },
  {
    title: '提交 / 审核说明',
    dataIndex: 'verification_message',
    // 说明可能较长：单行省略，全文由 title 提供（旧站同一处理）
    render: (_: unknown, row: AdminVerification) => {
      const msg = row.verification_message.trim()
      if (msg === '') return <span style={{ color: 'var(--color-text-3)' }}>—</span>
      return (
        <span title={msg} style={{ display: 'inline-block', maxWidth: 280, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', verticalAlign: 'bottom' }}>
          {msg}
        </span>
      )
    },
  },
  {
    title: '认证时间',
    dataIndex: 'verified_at',
    width: 180,
    render: (_: unknown, row: AdminVerification) => row.verified_at ?? '—',
  },
  { title: '注册时间', dataIndex: 'created_at', width: 180 },
]

/**
 * 实名审核列表 `/identity/verifications`。
 *
 * 关键状态机事实（决定页面交互）：
 *   - `{id}` 是**会员 ID**，不是独立的审核记录 ID；
 *   - 只有 pending 能审核，重复审核/已认证是终态（后端 422）；
 *   - 驳回**必须**填原因：它会写进 verification_message 展示给用户。
 *
 * 因此：非 pending 行的按钮禁用；驳回弹窗的表单必填，并在前端按 rune 计长度
 * （与后端 `utf8.RuneCountInString` 对齐，中文不被多算）。
 */
export function VerificationListPage() {
  const queryClient = useQueryClient()
  const [form] = Form.useForm<RejectFormValues>()

  const [page, setPage] = useState(1)
  const [status, setStatus] = useState<VerificationStatus | 'all'>('pending')
  const [target, setTarget] = useState<ReviewTarget | null>(null)
  /**
   * 操作成功提示。
   *
   * 不用 Arco 的 `Message`：它在 React 19 下走 `ReactDOM.render`（已移除），
   * 会抛 `CopyReactDOM.render is not a function`，提示一次都弹不出来。
   * 用页面内 Alert 更可靠，也让人知道「刚才是这一行被处理了」。
   */
  const [notice, setNotice] = useState<string | null>(null)

  const verifications = useQuery({
    queryKey: ['identity', 'verifications', page, status],
    queryFn: () =>
      listVerifications({
        page,
        pageSize: PAGE_SIZE,
        // 只对后端白名单的三个值带 status；'all' 表示不过滤
        ...(status === 'all' ? {} : { status }),
      }),
    // 翻页时保留上一页，避免整表闪成加载态
    placeholderData: keepPreviousData,
  })

  const approve = useMutation({
    mutationFn: (row: AdminVerification) => approveVerification(row.id),
    onSuccess: (_data, row) => {
      setNotice(`已通过会员 ${row.id} 的实名申请`)
      setTarget(null)
      // 审核改的是服务端状态：必须重拉，否则按钮还停在可点状态
      void queryClient.invalidateQueries({ queryKey: ['identity', 'verifications'] })
    },
  })

  const reject = useMutation({
    mutationFn: (vars: { row: AdminVerification; message: string }) =>
      rejectVerification(vars.row.id, vars.message),
    onSuccess: (_data, vars) => {
      setNotice(`已驳回会员 ${vars.row.id} 的实名申请`)
      setTarget(null)
      form.resetFields()
      void queryClient.invalidateQueries({ queryKey: ['identity', 'verifications'] })
    },
  })

  const openApprove = (row: AdminVerification) => {
    approve.reset()
    setTarget({ kind: 'approve', row })
  }

  const openReject = (row: AdminVerification) => {
    reject.reset()
    form.resetFields()
    setTarget({ kind: 'reject', row })
  }

  const closeModal = () => {
    setTarget(null)
    form.resetFields()
  }

  const submitReject = () => {
    // `target?.kind` 同时覆盖 null 与非驳回分支；不用 `target === null || …`
    if (target?.kind !== 'reject') return
    form
      .validate()
      .then((values) => {
        reject.mutate({ row: target.row, message: values.message.trim() })
      })
      .catch(() => {
        // 校验失败由表单项就地提示；这里不需要额外弹窗
        return undefined
      })
  }

  const columns: TableColumnProps<AdminVerification>[] = [
    ...columnsBase,
    {
      title: '操作',
      // 显式 key：默认用 dataIndex 作列 key，复用 'id' 会与「会员 ID」列撞 key
      key: 'actions',
      dataIndex: 'id',
      width: 150,
      fixed: 'right',
      render: (_: unknown, row: AdminVerification) =>
        canReview(row.verification_status) ? (
          <Space size={4}>
            <Button
              type="text"
              size="small"
              // isPending 为 false 时不会读到 variables（尚未 mutate 过），短路保证安全
              loading={approve.isPending && approve.variables.id === row.id}
              onClick={() => {
                openApprove(row)
              }}
            >
              通过
            </Button>
            <Button
              type="text"
              size="small"
              status="danger"
              loading={reject.isPending && reject.variables.row.id === row.id}
              onClick={() => {
                openReject(row)
              }}
            >
              驳回
            </Button>
          </Space>
        ) : (
          // 终态不给「再审一次」的入口：后端会以 422 拒绝，按钮只会制造困惑
          <span style={{ color: 'var(--color-text-3)' }}>已处理</span>
        ),
    },
  ]

  const renderBody = () => {
    if (verifications.isPending) {
      return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
    }
    if (verifications.isError) {
      return <Empty description="实名审核列表加载失败" />
    }
    if (verifications.data.data.length === 0) {
      return (
        <Empty
          description={status === 'pending' ? '没有待审核的实名申请' : '当前筛选条件下没有记录'}
        />
      )
    }
    return (
      <Table<AdminVerification>
        rowKey="id"
        columns={columns}
        data={verifications.data.data}
        loading={verifications.isFetching}
        pagination={{
          current: verifications.data.meta.page,
          pageSize: verifications.data.meta.page_size,
          total: verifications.data.meta.total,
          showTotal: true,
          onChange: (pageNumber: number) => {
            setPage(pageNumber)
          },
        }}
        border={{ wrapper: true, cell: true }}
        scroll={{ x: 1400 }}
      />
    )
  }

  return (
    <div>
      {/* 列表错误与变更错误分开显示：前者是「看不到数据」，后者是「你的操作没成功」 */}
      {verifications.isError && <ApiErrorBanner error={verifications.error} />}
      {notice !== null && (
        <Alert
          type="success"
          content={notice}
          closable
          onClose={() => {
            setNotice(null)
          }}
          style={{ marginBottom: 12 }}
        />
      )}

      <Space style={{ marginBottom: 12 }} wrap>
        <Select
          style={{ width: 160 }}
          value={status}
          onChange={(value: unknown) => {
            // Arco onChange 回传 any；未知值回落到「待审核」，不发非法筛选
            setStatus(
              value === 'all' || isVerificationStatus(value) ? value : 'pending',
            )
            setPage(1)
          }}
          options={FILTER_OPTIONS}
        />
        <Button
          loading={verifications.isFetching}
          onClick={() => {
            void verifications.refetch()
          }}
        >
          刷新
        </Button>
      </Space>

      {renderBody()}

      {/* 通过：理由可省略（后端落默认说明「审核通过」）。 */}
      <Modal
        title="审核通过"
        visible={target?.kind === 'approve'}
        onCancel={closeModal}
        onOk={() => {
          if (target?.kind === 'approve') approve.mutate(target.row)
        }}
        confirmLoading={approve.isPending}
        okText="确认通过"
        cancelText="取消"
        unmountOnExit
      >
        {approve.isError && <ApiErrorBanner error={approve.error} />}
        {target?.kind === 'approve' && (
          <div style={{ lineHeight: 1.8 }}>
            <div>
              会员 <strong>{target.row.display_name || target.row.id}</strong>
              （ID {target.row.id}）将标记为「已认证」。
            </div>
            <div style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
              这是终态：通过后不能再改回待审核。确认实名姓名
              {target.row.real_name.trim() === '' ? '（当前为空）' : `「${target.row.real_name}」`}
              与提交信息一致后再通过。
            </div>
          </div>
        )}
      </Modal>

      {/* 驳回：原因必填，会展示给用户。 */}
      <Modal
        title="驳回实名"
        visible={target?.kind === 'reject'}
        onCancel={closeModal}
        onOk={submitReject}
        confirmLoading={reject.isPending}
        okText="确认驳回"
        okButtonProps={{ status: 'danger' }}
        cancelText="取消"
        unmountOnExit
      >
        {reject.isError && <ApiErrorBanner error={reject.error} />}

        <div
          style={{
            marginBottom: 12,
            padding: '8px 12px',
            background: 'var(--color-warning-light-1)',
            border: '1px solid var(--color-warning-light-3)',
            borderRadius: 2,
            color: 'var(--color-text-2)',
            fontSize: 12,
            lineHeight: 1.6,
          }}
        >
          驳回原因会写入该会员的实名说明并展示给用户。请写清「哪一项不符 / 需要补充什么」，
          不要只写「不通过」。
        </div>

        <Form form={form} layout="vertical">
          <FormItem
            label="驳回原因"
            field="message"
            rules={[
              { required: true, message: '驳回必须填写原因' },
              {
                validator: (value: unknown, callback: (error?: string) => void) => {
                  const text = typeof value === 'string' ? value.trim() : ''
                  if (text === '') {
                    callback('驳回必须填写原因')
                    return
                  }
                  // 按 rune 计长度：后端 utf8.RuneCountInString 的口径
                  if (runeLength(text) > VERIFICATION_MESSAGE_MAX) {
                    callback(`最多 ${String(VERIFICATION_MESSAGE_MAX)} 个字符`)
                    return
                  }
                  callback()
                },
              },
            ]}
          >
            <Input.TextArea
              placeholder="例如：身份证姓名与账号实名不一致，请重新提交与本人一致的证件"
              autoSize={{ minRows: 3, maxRows: 6 }}
              maxLength={VERIFICATION_MESSAGE_MAX}
              showWordLimit
            />
          </FormItem>
        </Form>
      </Modal>
    </div>
  )
}

/** 供筛选控件收窄 Arco 回传的 `unknown`。 */
function isVerificationStatus(value: unknown): value is VerificationStatus {
  return typeof value === 'string' && VERIFICATION_STATUSES.some((item) => item === value)
}
