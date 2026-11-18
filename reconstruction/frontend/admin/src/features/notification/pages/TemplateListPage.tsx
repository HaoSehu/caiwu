import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Empty, Select, Space, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import type { Audience, Channel, TemplateDTO } from '../api'
import {
  audienceLabel,
  channelLabel,
  isAudience,
  isChannel,
  listTemplates,
} from '../api'

const PAGE_SIZE = 20

// 筛选项把「全部」做成显式选项（value 为空串），而不是依赖 Select 的
// 未受控空值：exactOptionalPropertyTypes 下不能在 JSX 里显式传 undefined，
// 且显式选项能让用户清楚「当前没有过滤」。
const CHANNEL_FILTERS: { value: Channel | ''; label: string }[] = [
  { value: '', label: '全部渠道' },
  { value: 'email', label: '邮件' },
  { value: 'sms', label: '短信' },
  { value: 'message', label: '站内信' },
]

const AUDIENCE_FILTERS: { value: Audience | ''; label: string }[] = [
  { value: '', label: '全部受众' },
  { value: 'user', label: '会员' },
  { value: 'customer', label: '客户' },
  { value: 'admin', label: '管理员' },
]

/**
 * Arco Select 的 onChange 签名是 `(value: any, ...)`（组件库未做泛型）。
 * 在 `strictTypeChecked` 下直接接收 any 会触发 no-unsafe-argument，
 * 因此回调参数按 unknown 接收并用守卫收窄——顺带保证下拉里即便出现
 * 意外取值，也不会把非法枚举写进查询参数。
 */
function asChannelFilter(value: unknown): Channel | '' | null {
  if (value === '') return ''
  return isChannel(value) ? value : null
}

function asAudienceFilter(value: unknown): Audience | '' | null {
  if (value === '') return ''
  return isAudience(value) ? value : null
}

const columns: TableColumnProps<TemplateDTO>[] = [
  // ID 是后端序列化的字符串，原样展示，不做数值化
  { title: 'ID', dataIndex: 'id', width: 90 },
  {
    title: '渠道',
    dataIndex: 'channel',
    width: 100,
    render: (_: unknown, row: TemplateDTO) => <Tag>{channelLabel(row.channel)}</Tag>,
  },
  { title: '编码', dataIndex: 'code', width: 180 },
  { title: '名称', dataIndex: 'name' },
  {
    title: '受众',
    dataIndex: 'audience',
    width: 110,
    render: (_: unknown, row: TemplateDTO) => audienceLabel(row.audience),
  },
  {
    title: '启用状态',
    dataIndex: 'enabled',
    width: 110,
    render: (_: unknown, row: TemplateDTO) =>
      row.enabled ? <Tag color="green">已启用</Tag> : <Tag color="red">已停用</Tag>,
  },
]

/**
 * 通知模板列表（管理端维护视图）。
 *
 * 与发送路径的区别：这里**包含停用模板**——运营需要能看到全集，
 * 否则「为什么这条通知没发出去」在页面上无从查起。
 */
export function TemplateListPage() {
  const [page, setPage] = useState(1)
  const [channel, setChannel] = useState<Channel | ''>('')
  const [audience, setAudience] = useState<Audience | ''>('')

  const { data, isPending, isError, error } = useQuery({
    // 筛选条件进 queryKey：切筛选必须重新取数，不能命中旧缓存
    queryKey: ['notification', 'templates', page, channel, audience],
    queryFn: () =>
      listTemplates({
        page,
        page_size: PAGE_SIZE,
        ...(channel === '' ? {} : { channel }),
        ...(audience === '' ? {} : { audience }),
      }),
  })

  const filterBar = (
    <Space style={{ marginBottom: 12 }}>
      <Select
        value={channel}
        options={CHANNEL_FILTERS}
        style={{ width: 140 }}
        onChange={(value: unknown) => {
          const next = asChannelFilter(value)
          if (next === null) return
          setChannel(next)
          // 换筛选回到第一页：留在第 5 页却只有 2 页数据会显示空白表格
          setPage(1)
        }}
      />
      <Select
        value={audience}
        options={AUDIENCE_FILTERS}
        style={{ width: 140 }}
        onChange={(value: unknown) => {
          const next = asAudienceFilter(value)
          if (next === null) return
          setAudience(next)
          setPage(1)
        }}
      />
    </Space>
  )

  if (isPending) {
    return (
      <>
        {filterBar}
        <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
      </>
    )
  }

  if (isError) {
    return (
      <>
        {filterBar}
        <ApiErrorBanner error={error} />
        <Empty description="模板列表加载失败" />
      </>
    )
  }

  return (
    <>
      {filterBar}
      {data.data.length === 0 ? (
        <Empty description="没有符合条件的模板" />
      ) : (
        <Table<TemplateDTO>
          rowKey="id"
          columns={columns}
          data={data.data}
          pagination={{
            current: data.meta.page,
            pageSize: data.meta.page_size,
            total: data.meta.total,
            showTotal: true,
            onChange: (nextPage) => {
              setPage(nextPage)
            },
          }}
          border={{ wrapper: true, cell: true }}
          scroll={{ x: 900 }}
        />
      )}
    </>
  )
}
