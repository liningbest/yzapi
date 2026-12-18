import { useMemo, useState } from 'react';
import {
  App,
  Button,
  Card,
  Form,
  Input,
  InputNumber,
  Popconfirm,
  Select,
  Space,
  Switch,
  Table,
  Tooltip,
  Typography,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { CrownOutlined, DeleteOutlined, EditOutlined, PlusOutlined, TeamOutlined } from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { modelGroupsApi, userGroupsApi } from '@/api';
import { committedResult } from '@/api/client';
import { EmptyState, FilterBar, FormDrawer, NeutralTag, PageHeader, ProportionBar, TypeTag } from '@/components';
import { useTableQuery } from '@/hooks/useTableQuery';
import type { UserGroup, UserGroupInput } from '@/types';
import { PRIMARY, SEMANTIC } from '@/utils/constants';
import { useSiteStore } from '@/stores/site';
import { isWriteAdmin, useAuthStore } from '@/stores/auth';
import { QUOTA_UNITS, formatMoney, formatNumber, formatTokens, joinQuota, splitQuota } from '@/utils/format';

interface Filters {
  q?: string;
}

interface FormValues {
  name: string;
  max_concurrency: number;
  key_max_concurrency: number;
  tokens_per_minute?: number;
  requests_per_minute?: number;
  quota_amount: number;
  quota_unit: string;
  model_group_ids: number[];
  enabled: boolean;
  note?: string;
  billing_factor: number;
  money_quota: number;
  allow_codex_persistent?: boolean;
  allow_persistent?: boolean;
  persistent_max_tokens?: number;
  max_reasoning_effort?: string;
  reasoning_effort_action?: string;
}

const DEFAULT_VALUES: FormValues = {
  name: '',
  max_concurrency: 0,
  key_max_concurrency: 0,
  tokens_per_minute: 0,
  requests_per_minute: 0,
  quota_amount: 0,
  quota_unit: 'token',
  model_group_ids: [],
  enabled: true,
  note: '',
  billing_factor: 1,
  money_quota: 0,
  allow_codex_persistent: false,
  allow_persistent: false,
  persistent_max_tokens: 0,
  max_reasoning_effort: '',
  reasoning_effort_action: 'downgrade',
};

function toFormValues(g: UserGroup): FormValues {
  const q = splitQuota(g.token_quota);
  return {
    name: g.name,
    max_concurrency: g.max_concurrency,
    key_max_concurrency: g.key_max_concurrency,
    tokens_per_minute: g.tokens_per_minute ?? 0,
    requests_per_minute: g.requests_per_minute ?? 0,
    quota_amount: q.amount,
    quota_unit: q.unit,
    model_group_ids: g.model_group_ids ?? [],
    enabled: g.enabled,
    note: g.note,
    billing_factor: g.billing_factor ?? 1,
    money_quota: g.money_quota ?? 0,
    allow_codex_persistent: g.allow_codex_persistent ?? false,
    allow_persistent: g.allow_persistent ?? false,
    persistent_max_tokens: g.persistent_max_tokens ?? 0,
    max_reasoning_effort: g.max_reasoning_effort ?? '',
    reasoning_effort_action: g.reasoning_effort_action || 'downgrade',
  };
}

function quotaColor(used: number, quota: number): string {
  if (!quota) return PRIMARY;
  const r = used / quota;
  if (r >= 0.9) return SEMANTIC.danger;
  if (r >= 0.7) return SEMANTIC.warning;
  return PRIMARY;
}

export default function UserGroups() {
  const { t } = useTranslation(['userGroups', 'common']);
  const canWrite = useAuthStore((s) => isWriteAdmin(s.user));
  const { message } = App.useApp();
  const qc = useQueryClient();
  const { params, pagination, setFilters } = useTableQuery<Filters>({});
  const [drawer, setDrawer] = useState<{ open: boolean; record?: UserGroup }>({ open: false });
  const [form] = Form.useForm<FormValues>();

  const list = useQuery({
    queryKey: ['user-groups', params],
    queryFn: () => userGroupsApi.list(params),
    placeholderData: (prev) => prev,
  });
  const modelGroups = useQuery({
    queryKey: ['model-groups', 'options'],
    queryFn: () => modelGroupsApi.list({ page_size: 200 }),
  });

  const modelGroupOptions = useMemo(
    () =>
      (modelGroups.data?.items ?? []).map((g) => ({
        value: g.id,
        label: g.name,
        type: g.type,
      })),
    [modelGroups.data],
  );

  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: ['user-groups'] });
    void qc.invalidateQueries({ queryKey: ['user', 'models'] });
    void qc.invalidateQueries({ queryKey: ['user', 'group'] });
  };

  const savedButStale = (e: unknown) => {
    if (!committedResult(e)) return;
    message.warning(t('common:common.savedRuntimeStale'), 8);
    setDrawer({ open: false });
    invalidate();
  };
  const createMut = useMutation({
    mutationFn: (body: UserGroupInput) => userGroupsApi.create(body),
    onSuccess: () => {
      message.success(t('common:common.createSuccess'));
      setDrawer({ open: false });
      invalidate();
    },
    onError: savedButStale,
  });
  const updateMut = useMutation({
    mutationFn: ({ id, body }: { id: number; body: UserGroupInput }) => userGroupsApi.update(id, body),
    onSuccess: () => {
      message.success(t('common:common.updateSuccess'));
      setDrawer({ open: false });
      invalidate();
    },
    onError: savedButStale,
  });
  const removeMut = useMutation({
    mutationFn: (id: number) => userGroupsApi.remove(id),
    onSuccess: () => {
      message.success(t('common:common.deleteSuccess'));
      invalidate();
    },
  });
  const enabledMut = useMutation({
    mutationFn: ({ id, enabled }: { id: number; enabled: boolean }) => userGroupsApi.setEnabled(id, enabled),
    onSuccess: () => {
      message.success(t('common:common.operationSuccess'));
      invalidate();
    },
  });

  const openCreate = () => setDrawer({ open: true });
  const openEdit = (record: UserGroup) => setDrawer({ open: true, record });

  const submit = async () => {
    const v = await form.validateFields();
    const body: UserGroupInput = {
      name: v.name.trim(),
      max_concurrency: v.max_concurrency ?? 0,
      tokens_per_minute: v.tokens_per_minute ?? 0,
      requests_per_minute: v.requests_per_minute ?? 0,
      key_max_concurrency: v.key_max_concurrency ?? 0,
      token_quota: joinQuota(v.quota_amount ?? 0, v.quota_unit),
      model_group_ids: v.model_group_ids ?? [],
      enabled: drawer.record?.is_default ? true : v.enabled,
      note: v.note?.trim() ?? '',
      billing_factor: v.billing_factor ?? 1,
      money_quota: v.money_quota ?? 0,
      allow_codex_persistent: v.allow_codex_persistent ?? false,
      allow_persistent: v.allow_persistent ?? false,
      persistent_max_tokens: v.persistent_max_tokens ?? 0,
      max_reasoning_effort: v.max_reasoning_effort ?? '',
      reasoning_effort_action: v.reasoning_effort_action || 'downgrade',
    };
    if (drawer.record) updateMut.mutate({ id: drawer.record.id, body });
    else createMut.mutate(body);
  };

  const unlimited = t('common:common.unlimited');
  const currency = useSiteStore((s) => s.currency);

  const columns: ColumnsType<UserGroup> = [
    {
      title: t('common:common.name'),
      dataIndex: 'name',
      width: 170,
      ellipsis: true,
      render: (v: string, r) => (
        <Space size={8}>
          <Typography.Text strong>{v}</Typography.Text>
          {r.is_default ? (
            <NeutralTag>
              <CrownOutlined style={{ marginRight: 4, fontSize: 10 }} />
              {t('common:common.default')}
            </NeutralTag>
          ) : null}
        </Space>
      ),
    },
    {
      title: t('userGroups:concurrency'),
      dataIndex: 'max_concurrency',
      width: 120,
      render: (v: number, r) => (
        <div style={{ lineHeight: 1.5, whiteSpace: 'nowrap' }}>
          <div style={{ fontVariantNumeric: 'tabular-nums' }}>
            {v > 0 ? formatNumber(v) : <Typography.Text type="secondary">{unlimited}</Typography.Text>}
          </div>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            {t('userGroups:perKey')}{' '}
            {r.key_max_concurrency > 0 ? formatNumber(r.key_max_concurrency) : t('userGroups:inheritGroup')}
          </Typography.Text>
        </div>
      ),
    },
    {
      title: t('userGroups:billingFactorShort'),
      dataIndex: 'billing_factor',
      width: 72,
      align: 'right',
      render: (v: number) => <span style={{ fontVariantNumeric: 'tabular-nums' }}>×{v ?? 1}</span>,
    },
    {
      title: t('userGroups:usageOfQuota'),
      key: 'usage',
      width: 240,
      render: (_: unknown, r) => {
        const line = (used: string, quota: string | null, value: number, total: number) => (
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, whiteSpace: 'nowrap', fontSize: 12, lineHeight: 1.7 }}>
            <span style={{ fontVariantNumeric: 'tabular-nums', minWidth: 104 }}>
              {used}
              <Typography.Text type="secondary"> / {quota ?? unlimited}</Typography.Text>
            </span>
            {total > 0 ? <ProportionBar value={value} total={total} color={quotaColor(value, total)} width={48} /> : null}
          </div>
        );
        const used = r.tokens_used_month ?? 0;
        const money = r.money_used_month ?? 0;
        return (
          <div>
            {line(formatTokens(used), r.token_quota > 0 ? formatTokens(r.token_quota) : null, used, r.token_quota)}
            {line(formatMoney(money, currency), r.money_quota > 0 ? formatMoney(r.money_quota, currency) : null, money, r.money_quota)}
          </div>
        );
      },
    },
    {
      title: t('userGroups:modelGroups'),
      dataIndex: 'model_groups',
      minWidth: 120,
      render: (v: UserGroup['model_groups']) =>
        v && v.length ? (
          <Space size={[4, 4]} wrap>
            {v.map((g) => (
              <NeutralTag key={g.id}>{g.name}</NeutralTag>
            ))}
          </Space>
        ) : (
          <Typography.Text type="secondary">{t('userGroups:allModels')}</Typography.Text>
        ),
    },
    {
      title: t('userGroups:members'),
      dataIndex: 'members_count',
      width: 72,
      align: 'right',
      render: (v: number) => (
        <Space size={4}>
          <TeamOutlined style={{ color: 'var(--yz-text-secondary)' }} />
          <span style={{ fontVariantNumeric: 'tabular-nums' }}>{v ?? 0}</span>
        </Space>
      ),
    },
    {
      title: t('common:common.status'),
      dataIndex: 'enabled',
      width: 72,
      render: (v: boolean, r) => {
        const node = (
          <Switch
            size="small"
            checked={v}
            disabled={r.is_default || !canWrite}
            loading={enabledMut.isPending && enabledMut.variables?.id === r.id}
            onChange={(checked) => enabledMut.mutate({ id: r.id, enabled: checked })}
          />
        );
        return r.is_default ? <Tooltip title={t('common:error.is_default')}>{node}</Tooltip> : node;
      },
    },
    ...(canWrite
      ? [
          {
            title: t('common:common.actions'),
            key: 'actions',
            width: 90,
            fixed: 'right' as const,
            render: (_: unknown, r: UserGroup) => {
              const deleteDisabled = r.is_default || r.members_count > 0;
              const tip = r.is_default
                ? t('common:error.is_default')
                : r.members_count > 0
                  ? t('common:error.has_members')
                  : t('common:action.delete');
              return (
                <Space size={0}>
                  <Tooltip title={t('common:action.edit')}>
                    <Button type="text" size="small" icon={<EditOutlined />} onClick={() => openEdit(r)} />
                  </Tooltip>
                  <Tooltip title={tip}>
                    {deleteDisabled ? (
                      <Button type="text" size="small" danger icon={<DeleteOutlined />} disabled />
                    ) : (
                      <Popconfirm
                        title={t('common:common.confirmDeleteName', { name: r.name })}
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

  return (
    <div>
      <PageHeader
        title={t('userGroups:title')}
        subtitle={t('userGroups:subtitle')}
        extra={
          canWrite ? (
            <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
              {t('userGroups:add')}
            </Button>
          ) : null
        }
      />
      <Card className="yz-card">
        <FilterBar>
          <Input.Search
            style={{ width: 240 }}
            allowClear
            placeholder={t('userGroups:searchPlaceholder')}
            onSearch={(v) => setFilters({ q: v.trim() || undefined })}
          />
        </FilterBar>
        <Table<UserGroup>
          className="yz-table"
          size="middle"
          rowKey="id"
          columns={columns}
          dataSource={list.data?.items ?? []}
          loading={list.isLoading}
          scroll={{ x: 940 }}
          pagination={pagination(list.data?.total)}
          locale={{
            emptyText: (
              <EmptyState
                title={t('userGroups:empty')}
                hint={t('userGroups:emptyHint')}
                actionText={t('userGroups:add')}
                onAction={openCreate}
              />
            ),
          }}
        />
      </Card>

      <FormDrawer
        open={drawer.open}
        title={editing ? t('userGroups:editTitle', { name: editing.name }) : t('userGroups:addTitle')}
        onClose={() => setDrawer({ open: false })}
        onSubmit={() => void submit()}
        submitting={createMut.isPending || updateMut.isPending}
        width={560}
      >
        <Form
          key={editing?.id ?? 'create'}
          form={form}
          layout="vertical"
          autoComplete="off"
          initialValues={editing ? toFormValues(editing) : DEFAULT_VALUES}
        >
          <Form.Item
            name="name"
            label={t('common:common.name')}
            extra={t('userGroups:form.nameExtra')}
            rules={[
              { required: true, message: t('common:common.required') },
              { max: 64, message: t('userGroups:form.nameMax') },
            ]}
          >
            <Input placeholder={t('userGroups:form.namePlaceholder')} autoFocus />
          </Form.Item>
          <Form.Item
            name="max_concurrency"
            label={t('userGroups:maxConcurrency')}
            extra={t('userGroups:form.maxConcurrencyExtra')}
            rules={[{ required: true, message: t('common:common.required') }]}
          >
            <InputNumber min={0} max={100000} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item
            name="key_max_concurrency"
            label={t('userGroups:keyMaxConcurrency')}
            extra={t('userGroups:form.keyMaxConcurrencyExtra')}
            dependencies={['max_concurrency']}
            rules={[
              { required: true, message: t('common:common.required') },
              ({ getFieldValue }) => ({
                validator: (_, v: number) => {
                  const g = Number(getFieldValue('max_concurrency') ?? 0);
                  if (v > 0 && g > 0 && v > g) return Promise.reject(new Error(t('userGroups:form.keyExceedsGroup')));
                  return Promise.resolve();
                },
              }),
            ]}
          >
            <InputNumber min={0} max={100000} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="tokens_per_minute" label={t('userGroups:tokensPerMinute')} extra={t('userGroups:form.tokensPerMinuteExtra')}>
            <InputNumber min={0} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="requests_per_minute" label={t('userGroups:requestsPerMinute')} extra={t('userGroups:form.requestsPerMinuteExtra')}>
            <InputNumber min={0} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item label={t('userGroups:tokenQuota')} extra={t('userGroups:form.tokenQuotaExtra')} required>
            <Space.Compact style={{ width: '100%' }}>
              <Form.Item name="quota_amount" noStyle rules={[{ required: true, message: t('common:common.required') }]}>
                <InputNumber min={0} precision={0} style={{ width: '100%' }} />
              </Form.Item>
              <Form.Item name="quota_unit" noStyle>
                <Select
                  style={{ width: 120 }}
                  options={QUOTA_UNITS.map((u) => ({ value: u.key, label: t(`common:quotaUnit.${u.key}`) }))}
                />
              </Form.Item>
            </Space.Compact>
          </Form.Item>
          <Form.Item
            name="money_quota"
            label={t('userGroups:moneyQuota')}
            extra={t('userGroups:form.moneyQuotaExtra', { currency })}
            rules={[{ required: true, message: t('common:common.required') }]}
          >
            <InputNumber min={0} max={1e9} precision={2} style={{ width: '100%' }} addonBefore={currency === 'USD' ? '$' : '¥'} />
          </Form.Item>
          <Form.Item
            name="billing_factor"
            label={t('userGroups:billingFactor')}
            extra={t('userGroups:form.billingFactorExtra')}
            rules={[{ required: true, message: t('common:common.required') }]}
          >
            <InputNumber min={0.01} max={100} step={0.1} precision={4} style={{ width: '100%' }} addonBefore="×" />
          </Form.Item>
          <Form.Item
            name="max_reasoning_effort"
            label={t('common:adminExt.maxEffort')}
            extra={t('common:adminExt.maxEffortExtra')}
          >
            <Select
              options={[
                { value: '', label: t('common:adminExt.effortUnlimited') },
                { value: 'none', label: 'none' },
                { value: 'minimal', label: 'minimal' },
                { value: 'low', label: 'low' },
                { value: 'medium', label: 'medium' },
                { value: 'high', label: 'high' },
                { value: 'xhigh', label: 'xhigh' },
                { value: 'max', label: 'max' },
              ]}
            />
          </Form.Item>
          <Form.Item
            name="reasoning_effort_action"
            label={t('common:adminExt.effortAction')}
            extra={t('common:adminExt.effortActionExtra')}
          >
            <Select
              options={[
                { value: 'downgrade', label: t('common:adminExt.effortDowngrade') },
                { value: 'reject', label: t('common:adminExt.effortReject') },
              ]}
            />
          </Form.Item>
          <Form.Item name="allow_codex_persistent" valuePropName="checked" label="Codex Persistent" extra={t('common:adminExt.codexHint')}>
            <Switch />
          </Form.Item>
          <Form.Item name="allow_persistent" valuePropName="checked" label={t('common:adminExt.persistent')} extra={t('common:adminExt.persistentHint')}>
            <Switch />
          </Form.Item>
          <Form.Item name="persistent_max_tokens" label={t('common:adminExt.persistentLimit')} extra={t('common:adminExt.persistentLimitHint')}>
            <InputNumber min={0} max={128000} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item noStyle dependencies={['allow_codex_persistent', 'persistent_max_tokens']}>
            {({ getFieldValue }) => getFieldValue('allow_codex_persistent') && getFieldValue('persistent_max_tokens') > 0
              ? <Typography.Paragraph type="warning">{t('common:reason.capConflict')}</Typography.Paragraph> : null}
          </Form.Item>
          <Form.Item
            name="model_group_ids"
            label={t('userGroups:modelGroups')}
            extra={t('userGroups:form.modelGroupsExtra')}
            rules={[{ type: 'array', max: 100, message: t('userGroups:form.modelGroupsMax') }]}
          >
            <Select
              mode="multiple"
              allowClear
              showSearch
              optionFilterProp="label"
              placeholder={t('userGroups:form.modelGroupsPlaceholder')}
              loading={modelGroups.isLoading}
              options={modelGroupOptions}
              optionRender={(opt) => (
                <Space size={8}>
                  <span>{opt.data.label}</span>
                  <TypeTag type={opt.data.type} />
                </Space>
              )}
            />
          </Form.Item>
          <Form.Item
            name="enabled"
            label={t('common:common.status')}
            valuePropName="checked"
            extra={editing?.is_default ? t('common:error.is_default') : t('userGroups:form.enabledExtra')}
          >
            <Switch disabled={Boolean(editing?.is_default)} />
          </Form.Item>
          <Form.Item name="note" label={t('common:common.note')} rules={[{ max: 255, message: t('userGroups:form.noteMax') }]}>
            <Input.TextArea rows={3} maxLength={255} showCount placeholder={t('common:common.notePlaceholder')} />
          </Form.Item>
        </Form>
      </FormDrawer>
    </div>
  );
}
