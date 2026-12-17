import { Alert, Button, Card, Empty, Skeleton, Tag, Typography } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { useTranslation } from 'react-i18next';
import { useQuery } from '@tanstack/react-query';
import { userApi } from '@/api';
import { PageHeader } from '@/components';
import { formatDateTime } from '@/utils/format';

export default function Announcements() {
  const { t } = useTranslation('common');
  const q = useQuery({ queryKey: ['user', 'announcements'], queryFn: userApi.announcements });
  return <div>
    <PageHeader title={t('nav.announcements')} extra={<Button icon={<ReloadOutlined />} onClick={() => void q.refetch()}>{t('action.refresh')}</Button>} />
    {q.isError ? <Alert type="warning" message={t('portal.unavailable')} /> : q.isLoading ? <Skeleton active /> :
      !q.data?.items.length ? <Card className="yz-card"><Empty description={t('portal.noNews')} /></Card> :
      q.data.items.map(a => <Card key={a.id} className="yz-card" style={{ marginBottom: 14 }}>
        <Typography.Text type="secondary">{a.pinned && <Tag color="blue">{t('portal.pinned')}</Tag>}{formatDateTime(a.created_at)}</Typography.Text>
        <Typography.Title level={5} style={{ marginTop: 8, color: a.level === 'warning' ? 'var(--yz-warning)' : undefined }}>{a.title}</Typography.Title>
        <Typography.Paragraph style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere', marginBottom: 0 }}>{a.content}</Typography.Paragraph>
      </Card>)}
  </div>;
}
