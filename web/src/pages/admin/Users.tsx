import { useMemo, useState } from 'react';
import {
  Alert,
  App,
  Avatar,
  Button,
  Card,
  Divider,
  Form,
  Input,
  InputNumber,
  Modal,
  Popconfirm,
  Radio,
  Select,
  Space,
  Switch,
  Table,
  Tooltip,
  Typography,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import {
  DeleteOutlined,
  EditOutlined,
  KeyOutlined,
  LockOutlined,
  PlusOutlined,
  ReloadOutlined,
  UnlockOutlined,
  WalletOutlined,
} from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { operationApi, userGroupsApi, usersApi } from '@/api';
import { EmptyState, FilterBar, FormDrawer, NeutralTag, PageHeader, RoleTag, StatusDot, TimeCell } from '@/components';
import { useTableQuery } from '@/hooks/useTableQuery';
import { isWriteAdmin, useAuthStore } from '@/stores/auth';
import { useSiteStore } from '@/stores/site';
import type { AdminUser, Role, UserBillingInput, UserCreateInput, UserUpdateInput } from '@/types';
import { CHART_PALETTE } from '@/utils/constants';
import { formatMoney, formatTokens } from '@/utils/format';

interface Filters {
  role?: Role;
  group_id?: number;
  enabled?: boolean;
  q?: string;
}

interface CreateFormValues extends UserCreateInput {
  confirm: string;
}

interface ResetFormValues {
  password: string;
  confirm: string;
}

const USERNAME_RE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

/** Form values -> API: an empty field means 0 (inherit / no cap). */
function billingBody(v: UserBillingInput): Required<UserBillingInput> {
  return { billing_factor: v.billing_factor ?? 0, token_quota: v.token_quota ?? 0, money_quota: v.money_quota ?? 0 };
}

function BillingFields() {
  const { t } = useTranslation(['users', 'common']);
  const currency = useSiteStore((s) => s.currency);
  return (
    <>
      <Divider plain orientation="left" style={{ fontSize: 13 }}>
        {t('users:billing.title')}
      </Divider>
      <Form.Item
        name="billing_factor"
        label={t('users:billing.factor')}
        extra={t('users:billing.factorExtra')}
        rules={[
          {
            validator: (_, v?: number | null) =>
              v == null || v === 0 || (v >= 0.01 && v <= 100) ? Promise.resolve() : Promise.reject(new Error(t('users:billing.factorRange'))),
          },
        ]}
      >
        <InputNumber min={0} max={100} step={0.1} precision={4} style={{ width: '100%' }} addonBefore="×" placeholder={t('users:billing.inherit')} />
      </Form.Item>
      <Form.Item name="token_quota" label={t('users:billing.tokenQuota')} extra={t('users:billing.tokenQuotaExtra')}>
        <InputNumber min={0} precision={0} style={{ width: '100%' }} placeholder={t('common:common.unlimited')} />
      </Form.Item>
      <Form.Item name="money_quota" label={t('users:billing.moneyQuota')} extra={t('users:billing.moneyQuotaExtra', { currency })}>
        <InputNumber
          min={0}
          max={1e9}
          precision={2}
          style={{ width: '100%' }}
          addonBefore={currency === 'USD' ? '$' : '¥'}
          placeholder={t('common:common.unlimited')}
        />
      </Form.Item>
    </>
  );
}

function avatarColor(name: string): string {
  let h = 0;
  for (let i = 0; i < name.length; i++) h = (h * 31 + name.charCodeAt(i)) >>> 0;
  return CHART_PALETTE[h % CHART_PALETTE.length];
}

export default function Users() {
  const { t } = useTranslation(['users', 'common']);
  const { message } = App.useApp();
  const qc = useQueryClient();
  const me = useAuthStore((s) => s.user);
  const canWrite = isWriteAdmin(me);
  const { filters, setFilters, params, pagination } = useTableQuery<Filters>({});
  const currency = useSiteStore((s) => s.currency);

  const [drawer, setDrawer] = useState<{ open: boolean; record?: AdminUser }>({ open: false });
  const [resetTarget, setResetTarget] = useState<AdminUser | null>(null);
  const [balanceTarget, setBalanceTarget] = useState<AdminUser | null>(null);
  const [balanceDelta, setBalanceDelta] = useState<number>(10);
  const [createForm] = Form.useForm<CreateFormValues>();
  const [editForm] = Form.useForm<UserUpdateInput>();
  const [resetForm] = Form.useForm<ResetFormValues>();

  const list = useQuery({
    queryKey: ['users', params],
    queryFn: () => usersApi.list(params),
    placeholderData: (prev) => prev,
  });
  const groups = useQuery({
    queryKey: ['user-groups', 'options'],
    queryFn: () => userGroupsApi.list({ page_size: 200 }),
  });

  const groupOptions = useMemo(
    () => (groups.data?.items ?? []).map((g) => ({ value: g.id, label: g.name })),
    [groups.data],
  );
  const defaultGroupId = useMemo(() => groups.data?.items.find((g) => g.is_default)?.id, [groups.data]);

  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: ['users'] });
    void qc.invalidateQueries({ queryKey: ['user-groups'] });
  };

  // The global request interceptor already toasts the backend's message (incl. last_admin).
  const handleError = (_e: unknown) => {};

  const createMut = useMutation({
    mutationFn: (body: UserCreateInput) => usersApi.create(body),
    onSuccess: () => {
      message.success(t('common:common.createSuccess'));
      setDrawer({ open: false });
      invalidate();
    },
  });
  const updateMut = useMutation({
    mutationFn: ({ id, body }: { id: number; body: UserUpdateInput }) => usersApi.update(id, body),
    onSuccess: () => {
      message.success(t('common:common.updateSuccess'));
      setDrawer({ open: false });
      invalidate();
    },
    onError: handleError,
  });
  const removeMut = useMutation({
    mutationFn: (id: number) => usersApi.remove(id),
    onSuccess: () => {
      message.success(t('common:common.deleteSuccess'));
      invalidate();
    },
    onError: handleError,
  });
  const enabledMut = useMutation({
    mutationFn: ({ id, enabled }: { id: number; enabled: boolean }) => usersApi.setEnabled(id, enabled),
    onSuccess: () => {
      message.success(t('common:common.operationSuccess'));
      invalidate();
    },
    onError: handleError,
  });
  const unlockMut = useMutation({
    mutationFn: (id: number) => usersApi.unlock(id),
    onSuccess: () => {
      message.success(t('users:unlockSuccess'));
      invalidate();
    },
  });
  const resetMut = useMutation({
    mutationFn: ({ id, password }: { id: number; password: string }) => usersApi.resetPassword(id, password),
    onSuccess: () => {
      message.success(t('users:resetSuccess'));
      setResetTarget(null);
      invalidate();
    },
    onError: handleError,
  });
  const balanceMut = useMutation({
    mutationFn: ({ id, amount }: { id: number; amount: number }) => operationApi.adjustUserBalance(id, amount),
    onSuccess: (res) => {
      if (res.balance_unavailable || typeof res.balance !== 'number') {
        message.success(t('common:adminExt.balanceUpdatedUnavailable'));
      } else {
        message.success(t('common:adminExt.balanceUpdated', { amount: formatMoney(res.balance, currency) }));
      }
      setBalanceTarget(null);
      invalidate();
    },
    onError: handleError,
  });

  const openCreate = () => setDrawer({ open: true });
  const openEdit = (record: AdminUser) => setDrawer({ open: true, record });

  const toISOOrNull = (v?: string | null) => {
    if (!v || !v.trim()) return null;
    const d = new Date(v);
    return Number.isNaN(d.getTime()) ? null : d.toISOString();
  };

  const toLocalInput = (v?: string | null) => {
    if (!v) return '';
    const d = new Date(v);
    if (Number.isNaN(d.getTime())) return '';
    const pad = (n: number) => String(n).padStart(2, '0');
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  };

  const submitDrawer = async () => {
    if (drawer.record) {
      const values = await editForm.validateFields();
      const iso = toISOOrNull(values.expires_at);
      updateMut.mutate({
        id: drawer.record.id,
        body: {
          ...values,
          expires_at: iso,
          clear_expires_at: !iso && Boolean(drawer.record.expires_at),
          ...billingBody(values),
        },
      });
    } else {
      const values = await createForm.validateFields();
      createMut.mutate({
        username: values.username.trim(),
        email: values.email?.trim() || undefined,
        password: values.password,
        group_id: values.group_id,
        role: values.role,
        expires_at: toISOOrNull(values.expires_at),
        note: values.note,
        ...billingBody(values),
      });
    }
  };

  const submitReset = async () => {
    if (!resetTarget) return;
    const values = await resetForm.validateFields();
    resetMut.mutate({ id: resetTarget.id, password: values.password });
  };

  const isLastAdmin = (u: AdminUser) => Boolean(u.is_last_admin);
  const isSelf = (u: AdminUser) => me?.id === u.id;

  const small = { fontSize: 12, lineHeight: 1.5 } as const;
  const columns: ColumnsType<AdminUser> = [
    {
      title: t('common:common.username'),
      dataIndex: 'username',
      width: 190,
      render: (v: string, r) => (
        <Space size={10} align="center" style={{ whiteSpace: 'nowrap' }}>
          <Avatar size={28} shape="square" style={{ background: avatarColor(v), fontWeight: 600, fontSize: 12, borderRadius: 4 }}>
            {v.slice(0, 1).toUpperCase()}
          </Avatar>
          <div style={{ lineHeight: 1.4 }}>
            <div>
              <Typography.Text strong>{v}</Typography.Text>
              {isSelf(r) ? (
                <Typography.Text type="secondary" style={{ fontSize: 12, marginLeft: 6 }}>
                  {t('users:you')}
                </Typography.Text>
              ) : null}
            </div>
            <RoleTag role={r.role} />
          </div>
        </Space>
      ),
    },
    {
      title: `${t('common:common.userGroup')} / ${t('users:billing.factorShort')}`,
      dataIndex: 'group_name',
      width: 130,
      ellipsis: true,
      render: (v: string, r) => (
        <div style={{ lineHeight: 1.5 }}>
          <div style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>{v || '-'}</div>
          <Typography.Text type="secondary" style={small}>
            {r.billing_factor > 0 ? `×${r.billing_factor}` : t('users:billing.inherit')}
          </Typography.Text>
        </div>
      ),
    },
    {
      title: t('users:billing.month'),
      key: 'month',
      width: 150,
      render: (_: unknown, r) => (
        <div style={{ fontVariantNumeric: 'tabular-nums', ...small, whiteSpace: 'nowrap' }}>
          <div>
            {formatTokens(r.tokens_used_month ?? 0)}
            {r.token_quota > 0 ? <Typography.Text type="secondary"> / {formatTokens(r.token_quota)}</Typography.Text> : null}
          </div>
          <div>
            {formatMoney(r.money_used_month ?? 0, currency)}
            {r.money_quota > 0 ? <Typography.Text type="secondary"> / {formatMoney(r.money_quota, currency)}</Typography.Text> : null}
          </div>
          {r.balance_unavailable ? (
            <Typography.Text type="warning">{t('common:adminExt.balanceUnavailable')}</Typography.Text>
          ) : typeof r.balance === 'number' && r.balance !== 0 ? (
            <Typography.Text type="secondary">
              {t('common:adminExt.balanceLabel', { amount: formatMoney(r.balance, currency) })}
            </Typography.Text>
          ) : null}
        </div>
      ),
    },
    {
      title: t('common:common.status'),
      key: 'status',
      width: 170,
      render: (_, r) => {
        const locked = isLastAdmin(r) && r.enabled;
        const sw = (
          <Switch
            size="small"
            checked={r.enabled}
            disabled={locked || !canWrite}
            loading={enabledMut.isPending && enabledMut.variables?.id === r.id}
            onChange={(checked) => enabledMut.mutate({ id: r.id, enabled: checked })}
          />
        );
        const tags: React.ReactNode[] = [];
        if (!r.enabled) tags.push(<NeutralTag key="disabled" tone="danger">{t('common:common.disabled')}</NeutralTag>);
        if (r.locked) {
          tags.push(
            <Space key="locked" size={4}>
              <NeutralTag tone="danger">{t('common:common.locked')}</NeutralTag>
              {canWrite ? (
                <Button
                  size="small"
                  type="link"
                  icon={<UnlockOutlined />}
                  loading={unlockMut.isPending && unlockMut.variables === r.id}
                  onClick={() => unlockMut.mutate(r.id)}
                  style={{ padding: 0, height: 'auto' }}
                >
                  {t('common:action.unlock')}
                </Button>
              ) : null}
            </Space>,
          );
        }
        if (r.must_change_password) tags.push(<NeutralTag key="pw" tone="warning">{t('users:mustChangePassword')}</NeutralTag>);
        if (r.expires_at) {
          const expired = new Date(r.expires_at).getTime() < Date.now();
          tags.push(
            <NeutralTag key="exp" tone={expired ? 'danger' : 'warning'}>
              {expired ? t('common:adminExt.expired') : t('common:adminExt.validUntil', { date: r.expires_at.slice(0, 10) })}
            </NeutralTag>,
          );
        }
        return (
          <Space size={6} wrap>
            {locked ? <Tooltip title={t('common:error.last_admin')}>{sw}</Tooltip> : sw}
            {tags.length === 0 ? <StatusDot tone="success">{t('users:normal')}</StatusDot> : tags}
          </Space>
        );
      },
    },
    {
      title: t('common:nav.keys'),
      dataIndex: 'api_keys_count',
      width: 80,
      render: (v: number) => (
        <Space size={4}>
          <KeyOutlined style={{ color: 'var(--yz-text-tertiary)' }} />
          <span style={{ fontVariantNumeric: 'tabular-nums' }}>{v ?? 0}</span>
        </Space>
      ),
    },
    {
      title: `${t('users:lastLogin')} / ${t('common:common.createdAt')}`,
      dataIndex: 'last_login_at',
      width: 150,
      render: (v: string | null, r) => (
        <div style={{ lineHeight: 1.5 }}>
          <TimeCell value={v} emptyText={t('common:common.never')} />
          <div style={{ ...small, color: 'var(--yz-text-tertiary)' }}>
            <TimeCell value={r.created_at} absolute />
          </div>
        </div>
      ),
    },
    {
      title: t('common:common.note'),
      dataIndex: 'note',
      ellipsis: true,
      minWidth: 100,
      render: (v: string) =>
        v ? (
          <Typography.Text type="secondary" ellipsis={{ tooltip: v }}>
            {v}
          </Typography.Text>
        ) : (
          <span style={{ color: 'var(--yz-text-tertiary)' }}>-</span>
        ),
    },
    ...(canWrite
      ? [
          {
            title: t('common:common.actions'),
            key: 'actions',
            width: 130,
            align: 'right' as const,
            render: (_: unknown, r: AdminUser) => {
              const lastAdmin = isLastAdmin(r);
              const self = isSelf(r);
              const deleteDisabled = lastAdmin || self;
              const deleteTip = lastAdmin ? t('common:error.last_admin') : self ? t('users:cannotDeleteSelf') : t('common:action.delete');
              return (
                <Space size={0}>
                  <Tooltip title={t('common:action.edit')}>
                    <Button type="text" size="small" icon={<EditOutlined />} onClick={() => openEdit(r)} />
                  </Tooltip>
                  <Tooltip title={t('common:adminExt.adjustBalance')}>
                    <Button type="text" size="small" icon={<WalletOutlined />} onClick={() => { setBalanceDelta(10); setBalanceTarget(r); }} />
                  </Tooltip>
                  <Tooltip title={t('common:action.resetPassword')}>
                    <Button
                      type="text"
                      size="small"
                      icon={<ReloadOutlined />}
                      onClick={() => setResetTarget(r)}
                    />
                  </Tooltip>
                  <Tooltip title={deleteTip}>
                    {deleteDisabled ? (
                      <Button type="text" size="small" danger icon={<DeleteOutlined />} disabled />
                    ) : (
                      <Popconfirm
                        title={t('common:common.confirmDeleteName', { name: r.username })}
                        okButtonProps={{ danger: true }}
                        onConfirm={() => removeMut.mutate(r.id)}
                      >
                        <Button type="text" size="small" danger icon={<DeleteOutlined />} />
                      </Popconfirm>
                    )}
                  </Tooltip>
                </Space>
              );
            },
          },
        ]
      : []),
  ];

  const editing = drawer.record;
  const editRoleLocked = Boolean(editing && isLastAdmin(editing));

  return (
    <div>
      <PageHeader
        title={t('users:title')}
        subtitle={t('users:subtitle')}
        extra={
          canWrite ? (
            <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
              {t('users:add')}
            </Button>
          ) : null
        }
      />
      <Card className="yz-card">
        <FilterBar>
          <Select
            style={{ width: 160 }}
            allowClear
            placeholder={t('common:common.role')}
            value={filters.role}
            onChange={(v) => setFilters({ role: v })}
            options={[
              { value: 'admin', label: t('common:role.admin') },
              { value: 'readonly_admin', label: t('common:role.readonly_admin') },
              { value: 'user', label: t('common:role.user') },
            ]}
          />
          <Select
            style={{ width: 160 }}
            allowClear
            showSearch
            optionFilterProp="label"
            placeholder={t('common:common.userGroup')}
            value={filters.group_id}
            onChange={(v) => setFilters({ group_id: v })}
            options={groupOptions}
            loading={groups.isLoading}
          />
          <Select
            style={{ width: 160 }}
            allowClear
            placeholder={t('common:common.status')}
            value={filters.enabled}
            onChange={(v) => setFilters({ enabled: v })}
            options={[
              { value: true, label: t('common:common.enabled') },
              { value: false, label: t('common:common.disabled') },
            ]}
          />
          <Input.Search
            style={{ width: 240 }}
            allowClear
            placeholder={t('users:searchPlaceholder')}
            onSearch={(v) => setFilters({ q: v.trim() || undefined })}
          />
        </FilterBar>
        <Table<AdminUser>
          className="yz-table"
          size="middle"
          rowKey="id"
          columns={columns}
          dataSource={list.data?.items ?? []}
          loading={list.isLoading}
          scroll={{ x: 980 }}
          pagination={pagination(list.data?.total)}
          locale={{
            emptyText: (
              <EmptyState title={t('users:empty')} hint={t('users:emptyHint')} actionText={t('users:add')} onAction={openCreate} />
            ),
          }}
        />
      </Card>

      <FormDrawer
        open={drawer.open}
        title={editing ? t('users:editTitle', { name: editing.username }) : t('users:addTitle')}
        onClose={() => setDrawer({ open: false })}
        onSubmit={() => void submitDrawer()}
        submitting={createMut.isPending || updateMut.isPending}
        width={560}
      >
        {editing ? (
          <Form
            key={editing.id}
            form={editForm}
            layout="vertical"
            autoComplete="off"
            initialValues={{
              email: editing.email || '',
              group_id: editing.group_id,
              role: editing.role,
              expires_at: toLocalInput(editing.expires_at),
              note: editing.note,
              billing_factor: editing.billing_factor || undefined,
              token_quota: editing.token_quota || undefined,
              money_quota: editing.money_quota || undefined,
            }}
          >
            <Form.Item label={t('common:common.username')}>
              <Input value={editing.username} readOnly disabled />
            </Form.Item>
            <Form.Item name="email" label={t('common:adminExt.emailOptional')}>
              <Input placeholder="user@example.com" />
            </Form.Item>
            <Form.Item
              name="role"
              label={t('common:common.role')}
              rules={[{ required: true, message: t('common:common.required') }]}
              extra={editRoleLocked ? t('common:error.last_admin') : t('users:form.roleExtra')}
            >
              <Radio.Group
                optionType="button"
                buttonStyle="solid"
                options={[
                  { value: 'user', label: t('common:role.user'), disabled: editRoleLocked },
                  { value: 'readonly_admin', label: t('common:role.readonly_admin'), disabled: editRoleLocked },
                  { value: 'admin', label: t('common:role.admin') },
                ]}
              />
            </Form.Item>
            <Form.Item name="expires_at" label={t('common:adminExt.expiresAt')} extra={t('common:adminExt.expiresAtExtra')}>
              <Input type="datetime-local" />
            </Form.Item>
            <Form.Item
              name="group_id"
              label={t('common:common.userGroup')}
              rules={[{ required: true, message: t('common:common.required') }]}
              extra={t('users:form.groupExtra')}
            >
              <Select showSearch optionFilterProp="label" options={groupOptions} loading={groups.isLoading} />
            </Form.Item>
            <Form.Item name="note" label={t('common:common.note')} rules={[{ max: 255, message: t('users:form.noteMax') }]}>
              <Input.TextArea rows={3} maxLength={255} showCount placeholder={t('common:common.notePlaceholder')} />
            </Form.Item>
            <BillingFields />
          </Form>
        ) : (
          <Form
            key="create"
            form={createForm}
            layout="vertical"
            autoComplete="off"
            initialValues={{ role: 'user', group_id: defaultGroupId }}
          >
            <Form.Item
              name="username"
              label={t('common:common.username')}
              extra={t('users:form.usernameExtra')}
              rules={[
                { required: true, message: t('common:common.required') },
                { min: 3, max: 64, message: t('users:form.usernameLength') },
                { pattern: USERNAME_RE, message: t('users:form.usernamePattern') },
              ]}
            >
              <Input placeholder={t('users:form.usernamePlaceholder')} autoFocus />
            </Form.Item>
            <Form.Item name="email" label={t('common:adminExt.emailOptional')}>
              <Input placeholder="user@example.com" />
            </Form.Item>
            <Form.Item
              name="role"
              label={t('common:common.role')}
              rules={[{ required: true, message: t('common:common.required') }]}
              extra={t('users:form.roleExtra')}
            >
              <Radio.Group
                optionType="button"
                buttonStyle="solid"
                options={[
                  { value: 'user', label: t('common:role.user') },
                  { value: 'readonly_admin', label: t('common:role.readonly_admin') },
                  { value: 'admin', label: t('common:role.admin') },
                ]}
              />
            </Form.Item>
            <Form.Item name="expires_at" label={t('common:adminExt.expiresAt')} extra={t('common:adminExt.expiresAtShortExtra')}>
              <Input type="datetime-local" />
            </Form.Item>
            <Form.Item
              name="group_id"
              label={t('common:common.userGroup')}
              rules={[{ required: true, message: t('common:common.required') }]}
              extra={t('users:form.groupExtra')}
            >
              <Select
                showSearch
                optionFilterProp="label"
                placeholder={t('common:common.please_select')}
                options={groupOptions}
                loading={groups.isLoading}
              />
            </Form.Item>
            <Form.Item
              name="password"
              label={t('common:common.password')}
              extra={t('users:form.passwordExtra')}
              rules={[
                { required: true, message: t('common:common.required') },
                { min: 12, max: 128, message: t('users:form.passwordLength') },
              ]}
            >
              <Input.Password prefix={<LockOutlined />} placeholder={t('users:form.passwordPlaceholder')} />
            </Form.Item>
            <Form.Item
              name="confirm"
              label={t('common:common.confirmPassword')}
              dependencies={['password']}
              rules={[
                { required: true, message: t('common:common.required') },
                ({ getFieldValue }) => ({
                  validator: (_, v: string) =>
                    !v || v === getFieldValue('password')
                      ? Promise.resolve()
                      : Promise.reject(new Error(t('users:form.passwordMismatch'))),
                }),
              ]}
            >
              <Input.Password prefix={<LockOutlined />} placeholder={t('users:form.confirmPlaceholder')} />
            </Form.Item>
            <Form.Item name="note" label={t('common:common.note')} rules={[{ max: 255, message: t('users:form.noteMax') }]}>
              <Input.TextArea rows={3} maxLength={255} showCount placeholder={t('common:common.notePlaceholder')} />
            </Form.Item>
            <BillingFields />
          </Form>
        )}
      </FormDrawer>

      <Modal
        open={Boolean(resetTarget)}
        title={t('users:resetTitle', { name: resetTarget?.username ?? '' })}
        onCancel={() => setResetTarget(null)}
        onOk={() => void submitReset()}
        okText={t('common:action.resetPassword')}
        confirmLoading={resetMut.isPending}
        destroyOnHidden
      >
        <Alert type="info" showIcon message={t('users:resetNotice')} style={{ marginBottom: 16 }} />
        <Form form={resetForm} layout="vertical" autoComplete="off">
          <Form.Item
            name="password"
            label={t('users:newPassword')}
            extra={t('users:form.passwordExtra')}
            rules={[
              { required: true, message: t('common:common.required') },
              { min: 12, max: 128, message: t('users:form.passwordLength') },
            ]}
          >
            <Input.Password prefix={<LockOutlined />} placeholder={t('users:form.passwordPlaceholder')} autoFocus />
          </Form.Item>
          <Form.Item
            name="confirm"
            label={t('common:common.confirmPassword')}
            dependencies={['password']}
            rules={[
              { required: true, message: t('common:common.required') },
              ({ getFieldValue }) => ({
                validator: (_, v: string) =>
                  !v || v === getFieldValue('password')
                    ? Promise.resolve()
                    : Promise.reject(new Error(t('users:form.passwordMismatch'))),
              }),
            ]}
          >
            <Input.Password prefix={<LockOutlined />} placeholder={t('users:form.confirmPlaceholder')} />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        open={Boolean(balanceTarget)}
        title={balanceTarget ? t('common:adminExt.adjustBalanceTitle', { name: balanceTarget.username }) : ''}
        onCancel={() => setBalanceTarget(null)}
        onOk={() => balanceTarget && balanceMut.mutate({ id: balanceTarget.id, amount: balanceDelta })}
        confirmLoading={balanceMut.isPending}
        destroyOnHidden
      >
        <Space direction="vertical" style={{ width: '100%' }} size={12}>
          <Typography.Text type={balanceTarget?.balance_unavailable ? 'warning' : 'secondary'}>
            {balanceTarget?.balance_unavailable || typeof balanceTarget?.balance !== 'number'
              ? t('common:adminExt.currentBalanceUnavailableHint')
              : t('common:adminExt.currentBalanceHint', { amount: formatMoney(balanceTarget.balance, currency) })}
          </Typography.Text>
          <InputNumber
            style={{ width: '100%' }}
            step={10}
            value={balanceDelta}
            onChange={(v) => setBalanceDelta(v ?? 0)}
            addonBefore={currency === 'USD' ? '$' : '¥'}
          />
        </Space>
      </Modal>
    </div>
  );
}
