import { useState } from 'react';
import { Alert, Button, Modal, Space, Table, Typography } from 'antd';
import { BarChartOutlined } from '@ant-design/icons';
import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { logsApi } from '@/api';
import type { LogDiagnostics, LogListParams } from '@/types';
import { formatMs, formatNumber } from '@/utils/format';

function average(ms: number, n: number) {
  if (!n) return '—';
  return (
    <Space size={5}>
      {formatMs(ms)}
      <Typography.Text type="secondary">({formatNumber(n)})</Typography.Text>
    </Space>
  );
}

export default function LogDiagnosticsButton({ params }: { params: LogListParams }) {
  const { t } = useTranslation('logs');
  const [open, setOpen] = useState(false);
  const { data, isFetching, isError } = useQuery({
    queryKey: ['logs', 'diagnostics', params],
    queryFn: () => logsApi.diagnostics(params),
    enabled: open,
    refetchOnWindowFocus: false,
  });
  const total = data?.stages.reduce((sum, row) => sum + row.total, 0) ?? 0;
  return (
    <>
      <Button icon={<BarChartOutlined />} onClick={() => setOpen(true)}>{t('diag.title')}</Button>
      <Modal title={t('diag.title')} open={open} onCancel={() => setOpen(false)} footer={null} width={1000}>
        {isError && <Alert type="error" message={t('diag.error')} />}
        <Typography.Paragraph type="secondary">{t('diag.scope')}</Typography.Paragraph>
        <Typography.Title level={5}>{t('diag.distribution')} · {formatNumber(total)}</Typography.Title>
        <Table<LogDiagnostics['stages'][number]>
          rowKey={(r) => r.stage || 'unknown'}
          size="small"
          scroll={{ x: 710 }}
          pagination={false}
          loading={isFetching}
          dataSource={data?.stages}
          columns={[
            { title: t('diag.stage'), render: (_, r) => t(`stages.${r.stage || 'unknown'}`, { defaultValue: r.stage }) },
            { title: t('diag.calls'), dataIndex: 'total', align: 'right' },
            { title: '< 10 s', dataIndex: 'under10', align: 'right' },
            { title: '10 – <55 s', dataIndex: 'from10', align: 'right' },
            { title: '55 – <65 s', dataIndex: 'near60', align: 'right', render: (v: number) => <b>{v}</b> },
            { title: '65 – <120 s', dataIndex: 'from65', align: 'right' },
            { title: '≥ 120 s', dataIndex: 'from120', align: 'right' },
          ]}
        />
        <Typography.Title level={5} style={{ marginTop: 24 }}>{t('diag.timings')}</Typography.Title>
        <Typography.Paragraph type="secondary">{t('diag.samples')}</Typography.Paragraph>
        <Table<LogDiagnostics['accounts'][number]>
          rowKey="account_id"
          size="small"
          scroll={{ x: 860 }}
          loading={isFetching}
          pagination={{ pageSize: 8, hideOnSinglePage: true, showSizeChanger: false }}
          dataSource={data?.accounts}
          columns={[
            { title: t('diag.account'), render: (_, r) => r.account_name || `#${r.account_id}` },
            { title: t('diag.calls'), dataIndex: 'calls', align: 'right' },
            { title: '499', dataIndex: 'disconnects', align: 'right' },
            { title: t('diag.header'), align: 'right', render: (_, r) => average(r.header_avg, r.headers) },
            { title: t('diag.slow'), dataIndex: 'slow_headers', align: 'right' },
            { title: t('diag.event'), align: 'right', render: (_, r) => average(r.event_avg, r.events) },
            { title: t('detail.firstContent'), align: 'right', render: (_, r) => average(r.content_avg, r.contents) },
          ]}
        />
      </Modal>
    </>
  );
}
