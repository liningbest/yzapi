import { useState } from 'react';
import { Navigate } from 'react-router-dom';
import { Alert, Button, Card, Table, Tabs, Typography } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { userApi } from '@/api';
import { PageHeader } from '@/components';
import type { BalanceEntry } from '@/types';
import { useIsCompact } from '@/hooks/useMediaQuery';
import { useSiteStore } from '@/stores/site';
import { useAuthStore } from '@/stores/auth';
import { formatDateTime } from '@/utils/format';
import { money, RedeemButton, useBalance } from './BalanceControls';

export default function Balance() {
  const { t } = useTranslation('common');
  const compact = useIsCompact();
  const enabled = useSiteStore(s => s.balanceEnabled);
  const loaded = useSiteStore(s => s.loaded);
  const user = useAuthStore(s => s.user?.id);
  const [tab, setTab] = useState('credits');
  const [page, setPage] = useState(1);
  const q = useBalance();
  const history = useQuery({ queryKey: ['user', 'balanceHistory', user, tab, page],
    queryFn: () => userApi.balanceHistory(tab, page), refetchInterval: tab === 'spend' && page === 1 ? 30000 : false, enabled: enabled && !!user });
  if (!loaded) return null;
  if (!enabled) return <Navigate replace to="/console/usage" />;
  const refresh = () => { void q.refetch(); void history.refetch(); };
  return <div>
    <PageHeader title={t('nav.balance')} extra={<Button icon={<ReloadOutlined />} onClick={refresh}>{t('action.refresh')}</Button>} />
    <Card className="yz-card" style={{ marginBottom: 16 }}>
      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap', gap: 12 }}>
        <div>
          <Typography.Text type="secondary">{t('portal.available')}</Typography.Text>
          {q.isError || (q.isSuccess && typeof q.data.balance !== 'number') ?
            <Alert type="warning" message={t('playground.balanceUnavailable')} onClick={refresh} style={{ cursor: 'pointer' }} /> :
            <Typography.Title level={2} style={{ margin: '5px 0 0', fontVariantNumeric: 'tabular-nums' }}>
              {q.data ? money(q.data.balance, q.data.currency) : '…'}
            </Typography.Title>}
        </div>
        <RedeemButton />
      </div>
    </Card>
    <Card className="yz-card">
      <Tabs activeKey={tab} items={['credits', 'spend'].map(key => ({ key, label: t('portal.' + key) }))}
        onChange={key => { setPage(1); setTab(key); }} />
      <Typography.Paragraph type="secondary">{t('portal.historyHint')}</Typography.Paragraph>
      {history.isError ? <Alert type="warning" message={t('portal.unavailable')} /> :
        <Table<BalanceEntry> size="small" loading={history.isLoading} tableLayout="fixed"
          dataSource={history.data?.items.map((entry, i) => ({ ...entry, key: i }))}
          pagination={{ pageSize: 15, current: page, total: history.data?.total, onChange: setPage, showSizeChanger: false }}
          columns={[
            { title: t('portal.time'), hidden: compact, width: 185, render: (_, r) => formatDateTime(r.at) },
            { title: t('portal.source'), render: (_, r) => <div style={{ overflowWrap: 'anywhere' }}>
              {r.model || t('portal.' + r.kind)}
              {compact && <div><Typography.Text type="secondary" style={{ fontSize: 12 }}>{formatDateTime(r.at)}</Typography.Text></div>}
              {r.request_id && <div><Typography.Text copyable type="secondary" className="yz-mono"
                style={{ fontSize: 12, wordBreak: 'break-all' }}>{r.request_id}</Typography.Text></div>}
            </div> },
            { title: t('portal.amount'), align: 'right', width: compact ? '40%' : 180,
              render: (_, r) => <Typography.Text type={r.amount > 0 ? 'success' : undefined}
                style={{ fontVariantNumeric: 'tabular-nums', overflowWrap: 'anywhere' }}>
                {r.amount > 0 && '+'}{money(r.amount, history.data!.currency, r.kind === 'spend' ? 'charge' : 'balance')}
                {r.partial && <div>{t('portal.partialBill')}</div>}
              </Typography.Text> },
          ]} />}
    </Card>
  </div>;
}
