import { useState } from 'react';
import {
  Alert,
  Button,
  Col,
  Divider,
  Form,
  Input,
  InputNumber,
  Modal,
  Row,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Typography,
  message,
} from 'antd';
import { DeleteOutlined, PlusOutlined } from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { operationApi, settingsApi } from '@/api';
import { isWriteAdmin, useAuthStore } from '@/stores/auth';
import type { AnnouncementItem, InviteCodeItem, OperationSettings, RedemptionCodeItem } from '@/types';
import { formatDateTime } from '@/utils/format';
import { SaveBar, useSaveSettings, useSyncForm } from './shared';

interface Props {
  data?: OperationSettings;
}

export default function OperationTab({ data }: Props) {
  const { t } = useTranslation('common');
  const canWrite = useAuthStore((s) => isWriteAdmin(s.user));
  const qc = useQueryClient();
  const [form] = Form.useForm<OperationSettings>();
  useSyncForm(form, data);
  const save = useSaveSettings((body: OperationSettings) => settingsApi.saveOperation(body));

  // Redemption codes
  const rcQuery = useQuery({ queryKey: ['admin', 'redemption-codes'], queryFn: operationApi.redemptionCodes });
  const [rcModal, setRcModal] = useState(false);
  const [createdCodes, setCreatedCodes] = useState<string[]>([]);
  const [rcForm] = Form.useForm();
  const createRC = useMutation({
    mutationFn: operationApi.createRedemptionCodes,
    onSuccess: (res) => {
      setCreatedCodes(res.codes);
      void qc.invalidateQueries({ queryKey: ['admin', 'redemption-codes'] });
      rcForm.resetFields();
      message.success(t('operation.redemptionCreated', { count: res.count }));
    },
  });
  const delRC = useMutation({
    mutationFn: operationApi.deleteRedemptionCode,
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['admin', 'redemption-codes'] }),
  });

  // Invite codes
  const invQuery = useQuery({ queryKey: ['admin', 'invite-codes'], queryFn: operationApi.inviteCodes });
  const [invCode, setInvCode] = useState('');
  const [invMaxUses, setInvMaxUses] = useState(1);
  const createInv = useMutation({
    mutationFn: operationApi.createInviteCode,
    onSuccess: (res) => {
      setInvCode('');
      void qc.invalidateQueries({ queryKey: ['admin', 'invite-codes'] });
      message.success(t('operation.inviteCreated', { code: res.code }));
    },
  });
  const delInv = useMutation({
    mutationFn: operationApi.deleteInviteCode,
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['admin', 'invite-codes'] }),
  });

  // Announcements
  const annQuery = useQuery({ queryKey: ['admin', 'announcements'], queryFn: operationApi.announcements });
  const [annModal, setAnnModal] = useState(false);
  const [annForm] = Form.useForm();
  const createAnn = useMutation({
    mutationFn: operationApi.createAnnouncement,
    onSuccess: () => {
      setAnnModal(false);
      annForm.resetFields();
      void qc.invalidateQueries({ queryKey: ['admin', 'announcements'] });
      message.success(t('operation.announcementPublished'));
    },
  });
  const delAnn = useMutation({
    mutationFn: operationApi.deleteAnnouncement,
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['admin', 'announcements'] }),
  });

  return (
    <div>
      <Form<OperationSettings>
        form={form}
        layout="vertical"
        disabled={!canWrite}
        initialValues={data}
        onFinish={(values) => save.mutate(values)}
      >
        <Typography.Paragraph type="secondary" style={{ marginBottom: 16 }}>
          {t('operation.desc')}
        </Typography.Paragraph>

        <Row gutter={[24, 0]}>
          <Col xs={24} md={6}>
            <Form.Item name="public_mode" label={t('operation.publicMode')} valuePropName="checked">
              <Switch />
            </Form.Item>
          </Col>
          <Col xs={24} md={6}>
            <Form.Item name="allow_registration" label={t('operation.allowRegistration')} valuePropName="checked">
              <Switch />
            </Form.Item>
          </Col>
          <Col xs={24} md={6}>
            <Form.Item name="require_invite_code" label={t('operation.requireInviteCode')} valuePropName="checked">
              <Switch />
            </Form.Item>
          </Col>
          <Col xs={24} md={6}>
            <Form.Item name="balance_enabled" label={t('operation.balanceEnabled')} valuePropName="checked">
              <Switch />
            </Form.Item>
          </Col>
        </Row>

        <Form.Item name="show_upstream_info" label={t('portal.upstream')} extra={t('portal.upstreamHint')} valuePropName="checked">
          <Switch />
        </Form.Item>

        <Row gutter={[24, 0]}>
          <Col xs={24} md={8}>
            <Form.Item name="initial_balance_micros" label={t('operation.initialBalance')} extra={t('operation.initialBalanceExtra')}>
              <InputNumber min={0} precision={0} style={{ width: '100%' }} />
            </Form.Item>
          </Col>
          <Col xs={24} md={8}>
            <Form.Item name="window_5h_money_micros" label={t('operation.window5h')} extra={t('operation.zeroUnlimited')}>
              <InputNumber min={0} precision={0} style={{ width: '100%' }} />
            </Form.Item>
          </Col>
          <Col xs={24} md={8}>
            <Form.Item name="window_24h_money_micros" label={t('operation.window24h')} extra={t('operation.zeroUnlimited')}>
              <InputNumber min={0} precision={0} style={{ width: '100%' }} />
            </Form.Item>
          </Col>
        </Row>

        <Form.Item name="email_blacklist" label={t('operation.emailBlacklist')} extra={t('operation.emailBlacklistExtra')}>
          <Input.TextArea rows={3} placeholder={'abuser@gmail.com\n@tempmail.org'} />
        </Form.Item>

        <Divider orientation="left" plain>
          {t('operation.oauthSection')}
        </Divider>
        <Row gutter={[24, 0]}>
          <Col xs={24} md={6}>
            <Form.Item name="oauth_enabled" label={t('operation.oauthEnabled')} valuePropName="checked">
              <Switch />
            </Form.Item>
          </Col>
          <Col xs={24} md={9}>
            <Form.Item name="oauth_provider_name" label={t('operation.oauthProviderName')}>
              <Input placeholder="GitHub / Company SSO" />
            </Form.Item>
          </Col>
          <Col xs={24} md={9}>
            <Form.Item name="oauth_scopes" label={t('operation.oauthScopes')}>
              <Input placeholder="openid email profile" />
            </Form.Item>
          </Col>
          <Col xs={24} md={12}>
            <Form.Item name="oauth_client_id" label={t('operation.oauthClientId')}>
              <Input />
            </Form.Item>
          </Col>
          <Col xs={24} md={12}>
            <Form.Item name="oauth_client_secret" label={t('operation.oauthClientSecret')}>
              <Input.Password placeholder={t('operation.oauthSecretPlaceholder')} />
            </Form.Item>
          </Col>
          <Col xs={24} md={12}>
            <Form.Item name="oauth_auth_url" label={t('operation.oauthAuthUrl')}>
              <Input placeholder="https://github.com/login/oauth/authorize" />
            </Form.Item>
          </Col>
          <Col xs={24} md={12}>
            <Form.Item name="oauth_token_url" label={t('operation.oauthTokenUrl')}>
              <Input placeholder="https://github.com/login/oauth/access_token" />
            </Form.Item>
          </Col>
          <Col xs={24} md={12}>
            <Form.Item name="oauth_userinfo_url" label={t('operation.oauthUserInfoUrl')}>
              <Input placeholder="https://api.github.com/user" />
            </Form.Item>
          </Col>
          <Col xs={24} md={12}>
            <Form.Item name="oauth_redirect_url" label={t('operation.oauthRedirectUrl')} extra={t('operation.oauthRedirectExtra')}>
              <Input placeholder="https://gateway.example.com/api/auth/oauth/callback" />
            </Form.Item>
          </Col>
        </Row>

        <SaveBar loading={save.isPending} />
      </Form>

      <Divider orientation="left" plain>
        {t('operation.redemptionSection')}
      </Divider>
      {canWrite ? (
        <Space style={{ marginBottom: 12 }}>
          <Button type="primary" icon={<PlusOutlined />} onClick={() => { setCreatedCodes([]); setRcModal(true); }}>
            {t('operation.createRedemptionBtn')}
          </Button>
        </Space>
      ) : null}
      <Table<RedemptionCodeItem>
        rowKey="id"
        size="small"
        pagination={{ pageSize: 8 }}
        dataSource={rcQuery.data?.items ?? []}
        columns={[
          { title: t('operation.prefix'), dataIndex: 'prefix', render: (v) => <span className="yz-mono">{v}***</span> },
          { title: t('operation.amount'), dataIndex: 'amount' },
          { title: t('operation.usedMax'), render: (_, r) => `${r.used_count} / ${r.max_uses}` },
          { title: t('operation.note'), dataIndex: 'note' },
          { title: t('operation.createdAt'), dataIndex: 'created_at', render: (v: string) => formatDateTime(v) },
          ...(canWrite
            ? [
                {
                  title: t('operation.actions'),
                  width: 80,
                  render: (_: unknown, r: RedemptionCodeItem) => (
                    <Button size="small" danger type="text" icon={<DeleteOutlined />} onClick={() => delRC.mutate(r.id)} />
                  ),
                },
              ]
            : []),
        ]}
      />

      <Divider orientation="left" plain>
        {t('operation.inviteSection')}
      </Divider>
      {canWrite ? (
        <Space style={{ marginBottom: 12 }} wrap>
          <Input placeholder={t('operation.invitePlaceholder')} value={invCode} onChange={(e) => setInvCode(e.target.value)} style={{ width: 220 }} />
          <InputNumber min={0} value={invMaxUses} onChange={(v) => setInvMaxUses(v ?? 1)} addonBefore={t('operation.usesLabel')} />
          <Button
            type="primary"
            icon={<PlusOutlined />}
            loading={createInv.isPending}
            onClick={() => createInv.mutate({ code: invCode || undefined, max_uses: invMaxUses })}
          >
            {t('operation.createInviteBtn')}
          </Button>
        </Space>
      ) : null}
      <Table<InviteCodeItem>
        rowKey="id"
        size="small"
        pagination={{ pageSize: 8 }}
        dataSource={invQuery.data?.items ?? []}
        columns={[
          { title: t('operation.inviteCodeCol'), dataIndex: 'code', render: (v) => <Typography.Text copyable className="yz-mono">{v}</Typography.Text> },
          { title: t('operation.usedMax'), render: (_, r) => `${r.used_count} / ${r.max_uses || t('operation.unlimited')}` },
          { title: t('operation.createdAt'), dataIndex: 'created_at', render: (v: string) => formatDateTime(v) },
          ...(canWrite
            ? [
                {
                  title: t('operation.actions'),
                  width: 80,
                  render: (_: unknown, r: InviteCodeItem) => (
                    <Button size="small" danger type="text" icon={<DeleteOutlined />} onClick={() => delInv.mutate(r.id)} />
                  ),
                },
              ]
            : []),
        ]}
      />

      <Divider orientation="left" plain>
        {t('operation.announcementSection')}
      </Divider>
      {canWrite ? (
        <Space style={{ marginBottom: 12 }}>
          <Button type="primary" icon={<PlusOutlined />} onClick={() => setAnnModal(true)}>
            {t('operation.publishAnnouncementBtn')}
          </Button>
        </Space>
      ) : null}
      <Table<AnnouncementItem>
        rowKey="id"
        size="small"
        pagination={{ pageSize: 8 }}
        dataSource={annQuery.data?.items ?? []}
        columns={[
          { title: t('operation.title'), dataIndex: 'title' },
          { title: t('operation.level'), dataIndex: 'level', render: (v) => <Tag color={v === 'warning' ? 'orange' : v === 'success' ? 'green' : 'blue'}>{v}</Tag> },
          { title: t('operation.enabled'), dataIndex: 'enabled', render: (v) => (v ? t('operation.yes') : t('operation.no')) },
          { title: t('operation.pinned'), dataIndex: 'pinned', render: (v) => (v ? t('operation.yes') : t('operation.no')) },
          { title: t('operation.content'), dataIndex: 'content', ellipsis: true },
          ...(canWrite
            ? [
                {
                  title: t('operation.actions'),
                  width: 80,
                  render: (_: unknown, r: AnnouncementItem) => (
                    <Button size="small" danger type="text" icon={<DeleteOutlined />} onClick={() => delAnn.mutate(r.id)} />
                  ),
                },
              ]
            : []),
        ]}
      />

      <Modal title={t('operation.createRedemptionBtn')} open={rcModal} onCancel={() => setRcModal(false)} footer={null} destroyOnClose>
        {createdCodes.length > 0 ? (
          <div>
            <Alert type="success" message={t('operation.redemptionSaveAlert')} style={{ marginBottom: 12 }} />
            <Input.TextArea readOnly rows={Math.min(10, createdCodes.length + 1)} value={createdCodes.join('\n')} className="yz-mono" />
          </div>
        ) : (
          <Form form={rcForm} layout="vertical" initialValues={{ count: 1, amount: 10, max_uses: 1 }} onFinish={(v) => createRC.mutate(v)}>
            <Form.Item name="count" label={t('operation.count')} rules={[{ required: true }]}>
              <InputNumber min={1} max={100} style={{ width: '100%' }} />
            </Form.Item>
            <Form.Item name="amount" label={t('operation.amountCurrency')} rules={[{ required: true }]}>
              <InputNumber min={0.01} step={1} style={{ width: '100%' }} />
            </Form.Item>
            <Form.Item name="max_uses" label={t('operation.maxUsesPerCode')} rules={[{ required: true }]}>
              <InputNumber min={1} style={{ width: '100%' }} />
            </Form.Item>
            <Form.Item name="note" label={t('operation.note')}>
              <Input />
            </Form.Item>
            <Button type="primary" htmlType="submit" block loading={createRC.isPending}>
              {t('operation.generate')}
            </Button>
          </Form>
        )}
      </Modal>

      <Modal title={t('operation.publishAnnouncementBtn')} open={annModal} onCancel={() => setAnnModal(false)} footer={null} destroyOnClose>
        <Form form={annForm} layout="vertical" initialValues={{ level: 'info', enabled: true, pinned: false }} onFinish={(v) => createAnn.mutate(v)}>
          <Form.Item name="title" label={t('operation.title')} rules={[{ required: true }]}>
            <Input />
          </Form.Item>
          <Form.Item name="level" label={t('operation.level')}>
            <Select
              options={[
                { value: 'info', label: t('operation.levelInfo') },
                { value: 'success', label: t('operation.levelSuccess') },
                { value: 'warning', label: t('operation.levelWarning') },
              ]}
            />
          </Form.Item>
          <Row gutter={16}>
            <Col span={12}>
              <Form.Item name="enabled" label={t('operation.enabled')} valuePropName="checked">
                <Switch />
              </Form.Item>
            </Col>
            <Col span={12}>
              <Form.Item name="pinned" label={t('operation.pinTop')} valuePropName="checked">
                <Switch />
              </Form.Item>
            </Col>
          </Row>
          <Form.Item name="content" label={t('operation.content')} rules={[{ required: true }]}>
            <Input.TextArea rows={4} />
          </Form.Item>
          <Button type="primary" htmlType="submit" block loading={createAnn.isPending}>
            {t('operation.publish')}
          </Button>
        </Form>
      </Modal>
    </div>
  );
}
