import { catalogInterval, Declarations, protocolNames, Observations, VerifiedEfforts } from '@/components/ModelCatalog';
import { useEffect, useMemo, useRef, useState } from 'react';
import {
  Alert,
  App,
  Button,
  Checkbox,
  Divider,
  Form,
  Input,
  InputNumber,
  Radio,
  Select,
  Space,
  Spin,
  Switch,
  Typography,
} from 'antd';
import {
  ApiOutlined,
  ArrowRightOutlined,
  DeleteOutlined,
  LinkOutlined,
  PlusOutlined,
  SearchOutlined,
} from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { accountsApi } from '@/api';
import { committedResult } from '@/api/client';
import type { NormalizedError } from '@/api';
import { FormDrawer, ProviderAvatar } from '@/components';
import type { AccountInput, AccountTestResult, ActivationStatus, ReasoningInfo, ModelMapping, ModelType, Protocol, Provider } from '@/types';
import { MODEL_TYPES, PROTOCOLS_BY_TYPE, PROTOCOL_LABELS } from '@/utils/constants';
import { PROVIDER_DOCS } from '@/utils/provider';
import MappingFeatures from './MappingFeatures';
import MappingReasoning from './MappingReasoning';
import DiscoverModal, { type MissingMapping } from './DiscoverModal';

interface Props {
  open: boolean;
  /** Account id when editing; undefined when creating. */
  id?: number;
  providers: Provider[];
  onClose: () => void;
  onSaved: () => void;
}

interface FormValues {
  provider: string;
  account_type?: string;
  type: ModelType;
  name: string;
  base_url: string;
  proxy_url?: string;
  api_key?: string;
  extra_api_keys_text?: string;
  clear_extra_api_keys?: boolean;
  clear_response_defaults?: boolean;
  protocols: Protocol[];
  responses_mode?: string;
  mappings: ModelMapping[];
  priority: number;
  weight: number;
  max_concurrency: number;
  passthrough_models?: boolean;
  endpoints?: string[];
  async_endpoints?: string[];
  test_model?: string;
  note?: string;
  enabled: boolean;
}


function protocolOptions(p: Provider | undefined, type: ModelType | undefined, accountType?: string): Protocol[] {
  if (!type) return [];
  const base = PROTOCOLS_BY_TYPE[type];
  if (!p || p.custom) return base.filter((x) => !p || p.protocols.includes(x));
  const at = p.account_types?.find((a) => a.key === accountType);
  const native = at?.protocols?.length ? at.protocols : p.protocols;
  return base.filter((x) => native.includes(x));
}

function defaultBaseUrl(p: Provider | undefined, accountType: string | undefined): string {
  if (!p) return '';
  const at = p.account_types?.find((a) => a.key === accountType);
  return at?.base_url || p.base_url;
}

const cleanPaths = (xs: string[] | undefined) => (xs ?? []).map((x) => x.trim()).filter(Boolean);

function toPayload(v: FormValues, isEdit: boolean, skipTest: boolean, accountId?: number): AccountInput {
  const apiKey = v.api_key?.trim();
  const extraRaw = v.extra_api_keys_text;
  let extraKeys: string[] | undefined;
  if (v.clear_extra_api_keys) {
    extraKeys = [];
  } else if (extraRaw !== undefined && extraRaw.trim() !== '') {
    extraKeys = extraRaw
      .split(/[\n,]/)
      .map((k) => k.trim())
      .filter(Boolean);
  }
  return {
    name: v.name.trim(),
    provider: v.provider,
    account_type: v.account_type || undefined,
    type: v.type,
    base_url: v.base_url.trim(),
    proxy_url: v.proxy_url?.trim() || '',
    api_key: apiKey || (isEdit ? undefined : ''),
    ...(extraKeys !== undefined ? { extra_api_keys: extraKeys } : {}),
    protocols: v.protocols ?? [],
    responses_mode: v.protocols?.includes('openai-responses') ? v.responses_mode || 'legacy' : 'legacy',
    ...(v.clear_response_defaults ? { responses_features: [] } : {}),
    mappings: (v.mappings ?? []).map((m) => ({
      ...(m.id ? { id: m.id } : {}),
      request_model: m.request_model.trim(),
      upstream_model: m.upstream_model.trim(),
      reasoning_levels: v.type === 'text' && v.protocols?.some(p => p === 'openai-completions' || p === 'openai-responses') ? m.reasoning_levels ?? [] : [],
      responses_features: v.type === 'text' && v.protocols?.includes('openai-responses') && !v.protocols.includes('custom-json') ? m.responses_features ?? [] : [],
    })),
    test_model: v.test_model || undefined,
    priority: v.priority ?? 100,
    weight: v.weight ?? 1,
    max_concurrency: v.max_concurrency ?? 0,
    passthrough_models: v.passthrough_models ?? false,
    ...(v.type === 'custom'
      ? {
          endpoints: cleanPaths(v.endpoints),
          async_endpoints: cleanPaths(v.async_endpoints),
        }
      : {}),
    enabled: v.enabled ?? true,
    note: v.note?.trim() || undefined,
    ...(skipTest ? { skip_test: true } : {}),
    ...(accountId ? { account_id: accountId } : {}),
  };
}

export default function AccountDrawer({ open, id, providers, onClose, onSaved }: Props) {
  const { t } = useTranslation(['accounts', 'common']);
  const { message } = App.useApp();
  const qc = useQueryClient();
  const [form] = Form.useForm<FormValues>();
  const isEdit = id !== undefined;

  const [testResult, setTestResult] = useState<{ ok: boolean; skipped?: boolean; title: string; detail?: string } | null>(null);
  const [validationError, setValidationError] = useState<string | null>(null);
  const [discover, setDiscover] = useState<{
    open: boolean;
    models: string[];
    status?: Record<string, ActivationStatus>;
  }>({ open: false, models: [] });
  // Latest non-empty discovered catalog in this drawer session, used to flag mappings
  // whose upstream model disappeared from the provider's list.
  const [discovered, setDiscovered] = useState<{
    models: string[];
    reasoning?: Record<string, ReasoningInfo>;
    status?: Record<string, ActivationStatus>;
  } | null>(null);
  const catalogRevision = useRef(0);
  const initialized = useRef(false);
  const [catalogChanged, setCatalogChanged] = useState(false);
  const prevDefault = useRef('');
  // What the last chosen preset filled in, so switching presets replaces untouched
  // prefills (as base_url does) instead of keeping the previous preset's values.
  const prevPrefill = useRef<{ sync: string[]; async: string[]; maps: string }>({ sync: [], async: [], maps: '' });

  const providerKey = Form.useWatch('provider', form);
  const accountType = Form.useWatch('account_type', form);
  const type = Form.useWatch('type', form);
  const protocols = Form.useWatch('protocols', form);
  const mode = Form.useWatch('responses_mode', form);
  const clearResponseDefaults = Form.useWatch('clear_response_defaults', form);
  const mappings = Form.useWatch('mappings', form);
  const clearExtraKeys = Form.useWatch('clear_extra_api_keys', form);
  const provider = useMemo(() => providers.find((p) => p.key === providerKey), [providers, providerKey]);

  const detail = useQuery({
    queryKey: ['admin', 'account', id],
    queryFn: () => accountsApi.get(id as number),
    enabled: open && isEdit,
    staleTime: 0,
    refetchOnWindowFocus: true,
    refetchInterval: q => catalogInterval(q.state.data?.catalog_status),
  });
  const extraKeys = Form.useWatch('extra_api_keys_text', form);
  const pendingKeys = clearExtraKeys || !!extraKeys?.trim();
  // A saved catalog can also belong to a disabled account. Only trust
  // declarations for the current connection and key pool.
  const saved = !pendingKeys && !catalogChanged ? detail.data : undefined;
  const savedModels = new Set(saved?.mappings?.map(m => m.upstream_model || m.request_model));
  const entry = (index: number) => {
    const m = mappings?.[index];
    const name = m?.upstream_model?.trim() || m?.request_model?.trim() || '';
    if (pendingKeys) return undefined;
    if (saved?.catalog_status && savedModels.has(name) && !detail.isFetching) return saved.discovered_reasoning?.[name];
    return discovered?.reasoning?.[name] ?? saved?.discovered_reasoning?.[name];
  };
  const inherited = !clearResponseDefaults && (detail.data?.responses_mode || 'legacy') === mode
    ? detail.data?.responses_features : undefined;

  useEffect(() => {
    catalogRevision.current++;
    initialized.current = false;
    if (open) {
      prevPrefill.current = { sync: [], async: [], maps: '' };
      setDiscovered(null);
      setCatalogChanged(false);
    }
  }, [open, id]);

  useEffect(() => {
    // Catalog updates must never reset an unsaved form.
    if (!open || !detail.data || initialized.current || detail.isFetching) return;
    initialized.current = true;
    const a = detail.data;
    form.setFieldsValue({
      provider: a.provider,
      account_type: a.account_type || undefined,
      type: a.type,
      name: a.name,
      base_url: a.base_url,
      proxy_url: a.proxy_url || '',
      api_key: '',
      extra_api_keys_text: '',
      protocols: a.protocols ?? [],
      responses_mode: a.responses_mode || 'legacy',
      clear_response_defaults: false,
      mappings: (a.mappings ?? []).map((m) => ({ ...m, responses_features: m.responses_features ?? [], reasoning_levels: m.reasoning_levels ?? [] })),
      priority: a.priority,
      weight: a.weight ?? 1,
      max_concurrency: a.max_concurrency,
      passthrough_models: a.passthrough_models ?? false,
      endpoints: a.endpoints ?? [],
      async_endpoints: a.async_endpoints ?? [],
      test_model: a.test_model || undefined,
      note: a.note,
      enabled: a.enabled,
    });
    prevDefault.current = defaultBaseUrl(
      providers.find((p) => p.key === a.provider),
      a.account_type,
    );
  }, [open, detail.data, detail.isFetching, form, providers]);

  // ---------- provider-driven defaults ----------
  const applyBaseUrl = (p: Provider | undefined, accountType: string | undefined) => {
    const def = defaultBaseUrl(p, accountType);
    const cur = ((form.getFieldValue('base_url') as string | undefined) ?? '').trim();
    if (!cur || cur === prevDefault.current) form.setFieldValue('base_url', def);
    prevDefault.current = def;
  };

  const onValuesChange = (changed: Partial<FormValues>) => {
    if (['provider', 'account_type', 'base_url', 'proxy_url', 'api_key', 'extra_api_keys_text',
      'clear_extra_api_keys', 'responses_mode', 'protocols', 'type'].some(k => k in changed)) {
      catalogRevision.current++;
      setCatalogChanged(true);
      setDiscovered(null);
    }
    if ('provider' in changed) {
      const p = providers.find((x) => x.key === changed.provider);
      if (!p) return;
      let at = form.getFieldValue('account_type') as string | undefined;
      if (p.account_types?.length) {
        if (!p.account_types.some((a) => a.key === at)) {
          at = p.account_types[0].key;
          form.setFieldValue('account_type', at);
        }
      } else {
        at = undefined;
        form.setFieldValue('account_type', undefined);
      }
      let ty = form.getFieldValue('type') as ModelType | undefined;
      if (!ty || !p.types.includes(ty)) {
        ty = p.types[0];
        form.setFieldValue('type', ty);
      }
      applyBaseUrl(p, at);
      form.setFieldValue('protocols', protocolOptions(p, ty, at));
      const same = (a: string[], b: string[]) => a.length === b.length && a.every((x, i) => x === b[i]);
      const prev = prevPrefill.current;
      const curSync = (form.getFieldValue('endpoints') as string[] | undefined) ?? [];
      const curAsync = (form.getFieldValue('async_endpoints') as string[] | undefined) ?? [];
      const nextSync = p.endpoints ?? [];
      const nextAsync = p.async_endpoints ?? [];
      if ((!curSync.length && !curAsync.length) || (same(curSync, prev.sync) && same(curAsync, prev.async))) {
        form.setFieldValue('endpoints', nextSync);
        form.setFieldValue('async_endpoints', nextAsync);
      }
      const curMaps = (form.getFieldValue('mappings') as ModelMapping[] | undefined) ?? [];
      const nextMaps = (p.default_mappings ?? []).map((m) => ({ request_model: m.request_model, upstream_model: m.upstream_model }));
      const mapsKey = (ms: ModelMapping[]) => JSON.stringify(ms.map((m) => [m?.request_model ?? '', m?.upstream_model ?? '', m?.responses_features ?? [], m?.reasoning_levels ?? []]));
      if (!curMaps.some((m) => m?.request_model?.trim()) ? nextMaps.length > 0 : prev.maps !== '' && mapsKey(curMaps) === prev.maps) {
        form.setFieldValue('mappings', nextMaps);
      }
      prevPrefill.current = { sync: nextSync, async: nextAsync, maps: nextMaps.length ? mapsKey(nextMaps) : '' };
    } else if ('account_type' in changed) {
      applyBaseUrl(provider, changed.account_type);
      form.setFieldValue('protocols', protocolOptions(provider, form.getFieldValue('type') as ModelType | undefined, changed.account_type));
    } else if ('type' in changed) {
      form.setFieldValue('protocols', protocolOptions(provider, changed.type, form.getFieldValue('account_type') as string | undefined));
    }
  };

  // ---------- validation ----------
  const validateAll = async (): Promise<FormValues | null> => {
    try {
      await form.validateFields({ recursive: true });
      return form.getFieldsValue(true) as FormValues;
    } catch (e) {
      const err = e as { errorFields?: { name: (string | number)[] }[] };
      const first = err.errorFields?.[0]?.name;
      if (first) form.scrollToField(first, { block: 'center', behavior: 'smooth' });
      return null;
    }
  };

  // ---------- mutations ----------
  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: ['admin', 'accounts'] });
    void qc.invalidateQueries({ queryKey: ['user', 'models'] });
    if (isEdit) void qc.invalidateQueries({ queryKey: ['admin', 'account', id] });
  };

  const saveMut = useMutation({
    mutationFn: (body: AccountInput) => (isEdit ? accountsApi.update(id, body) : accountsApi.create(body)),
    onSuccess: () => {
      message.success(t('common:common.saveSuccess'));
      invalidate();
      onSaved();
    },
    onError: (e: NormalizedError) => {
      if (e.status === 400 && e.code === 'validation_failed') setValidationError(e.message);
      if (committedResult(e)) {
        // Saved; only the runtime refresh failed. Never re-submit the create.
        message.warning(t('common:common.savedRuntimeStale'), 8);
        invalidate();
        onSaved();
      }
    },
  });

  const testMut = useMutation({
    mutationFn: (body: AccountInput) => accountsApi.test(body),
    onSuccess: (r: AccountTestResult) => {
      if (r.skipped) {
        setTestResult({ ok: true, skipped: true, title: t('accounts:test.skipped'), detail: r.message });
      } else if (r.ok) {
        setTestResult({
          ok: true,
          title: t('accounts:test.success'),
          detail: t('accounts:test.successDetail', { model: r.model || '-', latency: r.latency_ms ?? 0 }),
        });
      } else {
        setTestResult({ ok: false, title: t('accounts:test.failed'), detail: r.message });
      }
    },
    onError: (e: NormalizedError) => setTestResult({ ok: false, title: t('accounts:test.failed'), detail: e.message }),
  });

  const discoverMut = useMutation({
    mutationFn: accountsApi.discover,
    onMutate: () => catalogRevision.current,
    onSuccess: (r, _params, revision) => {
      if (revision !== catalogRevision.current) return;
      const models = r.models ?? [];
      setDiscover({ open: true, models, status: r.status });
      setDiscovered({ models, status: r.status, reasoning: r.reasoning });
    },
    onError: (e: NormalizedError) => {
      if (e.code === 'probe_busy') message.warning(t('accounts:discover.busy'));
      else message.error(e.message);
    },
    onSettled: () => invalidate(),
  });
  const status = discoverMut.isPending && saved?.catalog_status?.state !== 'expired' ? { state: 'refreshing' as const }
    : saved?.catalog_status ?? (discovered && !pendingKeys ? discoverMut.data?.catalog_status : undefined);

  const onSubmit = async () => {
    const v = await validateAll();
    if (!v) return;
    setValidationError(null);
    saveMut.mutate(toPayload(v, isEdit, false));
  };

  const onSkipAndSave = () => {
    const v = form.getFieldsValue(true) as FormValues;
    setValidationError(null);
    saveMut.mutate(toPayload(v, isEdit, true));
  };

  const onTest = async () => {
    const v = await validateAll();
    if (!v) return;
    setTestResult(null);
    testMut.mutate(toPayload(v, isEdit, false, id));
  };

  const onDiscover = () => {
    const baseUrl = ((form.getFieldValue('base_url') as string | undefined) ?? '').trim();
    const apiKey = ((form.getFieldValue('api_key') as string | undefined) ?? '').trim();
    if (!baseUrl) {
      message.warning(t('accounts:discover.needBaseUrl'));
      form.scrollToField('base_url', { block: 'center' });
      return;
    }
    if (!apiKey && !isEdit) {
      message.warning(t('accounts:discover.needKey'));
      form.scrollToField('api_key', { block: 'center' });
      return;
    }
    discoverMut.mutate({
      type,
      responses_mode: mode,
      provider: providerKey,
      account_type: (form.getFieldValue('account_type') as string | undefined) || undefined,
      protocols: (form.getFieldValue('protocols') as string[] | undefined) || undefined,
      base_url: baseUrl,
      proxy_url: ((form.getFieldValue('proxy_url') as string | undefined) ?? '').trim() || undefined,
      api_key: apiKey || undefined,
      ...(isEdit ? { account_id: id } : {}),
    });
  };

  const onDiscoverConfirm = (names: string[]) => {
    const cur = (form.getFieldValue('mappings') as ModelMapping[] | undefined) ?? [];
    form.setFieldValue('mappings', [...cur, ...names.map((n) => ({ request_model: n, upstream_model: n, reasoning_levels: [] }))]);
    setDiscover({ open: false, models: [] });
    void form.validateFields(['mappings']).catch(() => undefined);
  };

  const onRemoveMissing = (upstreamList: string[]) => {
    const drop = new Set(upstreamList.map((x) => x.trim()).filter(Boolean));
    if (!drop.size) return;
    const cur = (form.getFieldValue('mappings') as ModelMapping[] | undefined) ?? [];
    const next = cur.filter((m) => !drop.has((m?.upstream_model ?? '').trim()));
    const removed = cur.length - next.length;
    if (removed <= 0) return;
    form.setFieldValue('mappings', next);
    const tm = ((form.getFieldValue('test_model') as string | undefined) ?? '').trim();
    if (tm && drop.has(tm)) {
      form.setFieldValue('test_model', undefined);
    }
    message.info(t('accounts:discover.removedMissing', { count: removed }));
  };

  // ---------- derived ----------
  const mappedNames = useMemo(
    () =>
      Array.from(
        new Set(
          (mappings ?? []).flatMap((m) => [m?.request_model, m?.upstream_model]).filter((x): x is string => Boolean(x)),
        ),
      ),
    [mappings],
  );
  const upstreamModels = useMemo(
    () => Array.from(new Set((mappings ?? []).map((m) => m?.upstream_model?.trim()).filter((x): x is string => Boolean(x)))),
    [mappings],
  );
  const { missingMappings, missingByUpstream } = useMemo(() => {
    if (!discovered || discovered.models.length === 0) {
      return { missingMappings: [] as MissingMapping[], missingByUpstream: {} as Record<string, 'missing' | 'not_found'> };
    }
    const set = new Set(discovered.models);
    const list: MissingMapping[] = [];
    const byUp: Record<string, 'missing' | 'not_found'> = {};
    for (const m of mappings ?? []) {
      const up = m?.upstream_model?.trim();
      if (!up) continue;
      let reason: 'missing' | 'not_found' | null = null;
      if (!set.has(up)) reason = 'missing';
      else if (discovered.status?.[up] === 'not_found') reason = 'not_found';
      if (reason) {
        list.push({ request_model: m?.request_model?.trim() ?? '', upstream_model: up, reason });
        byUp[up] = reason;
      }
    }
    return { missingMappings: list, missingByUpstream: byUp };
  }, [discovered, mappings]);
  const protoOpts = protocolOptions(provider, type, accountType);
  const typeOptions = (provider?.types ?? MODEL_TYPES).map((x) => ({ label: t(`common:type.${x}`), value: x }));
  const docsUrl = providerKey ? PROVIDER_DOCS[providerKey] : undefined;
  const requiredRule = { required: true, message: t('common:common.required') };

  const providerLabel = (p: { key: string; name: string }) =>
    ['custom', 'custom-json', 'custom-anthropic'].includes(p.key) ? t('common:providerLabel.' + p.key) : p.name;
  const lockedKeys = isEdit && type ? providers.filter((p) => !p.types.includes(type)).map((p) => p.key) : [];
  const providerOptions = providers.map((p) => ({
    value: p.key,
    disabled: lockedKeys.includes(p.key) && p.key !== providerKey,
    searchText: `${providerLabel(p)} ${p.key}`,
    label: (
      <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
        <ProviderAvatar provider={p.key} size={20} />
        <span style={{ fontWeight: 500 }}>{providerLabel(p)}</span>
        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
          {p.types.map((x) => t(`common:type.${x}`)).join(' / ')}
        </Typography.Text>
      </div>
    ),
  }));

  const Section = ({ title }: { title: string }) => (
    <Divider orientation="left" orientationMargin={0} style={{ margin: '4px 0 12px', fontSize: 13 }}>
      {title}
    </Divider>
  );
  const twoCols: React.CSSProperties = { display: 'grid', gridTemplateColumns: '1fr 1fr', columnGap: 16 };

  return (
    <FormDrawer
      open={open}
      width={760}
      title={isEdit ? t('accounts:edit') : t('accounts:add')}
      onClose={onClose}
      onSubmit={() => void onSubmit()}
      submitting={saveMut.isPending}
      footerExtra={
        <Button icon={<ApiOutlined />} loading={testMut.isPending} onClick={() => void onTest()}>
          {t('common:action.testConnection')}
        </Button>
      }
    >
      <Spin spinning={isEdit && (detail.isLoading || (!initialized.current && detail.isFetching))}>
        {testResult ? (
          <Alert
            type={testResult.skipped ? 'info' : testResult.ok ? 'success' : 'error'}
            showIcon
            closable
            onClose={() => setTestResult(null)}
            message={testResult.title}
            description={testResult.detail}
            style={{ marginBottom: 16 }}
          />
        ) : null}
        {validationError ? (
          <Alert
            type="warning"
            showIcon
            closable
            onClose={() => setValidationError(null)}
            message={t('accounts:validation.title')}
            description={validationError}
            action={
              <Button size="small" loading={saveMut.isPending} onClick={onSkipAndSave}>
                {t('accounts:validation.skip')}
              </Button>
            }
            style={{ marginBottom: 16 }}
          />
        ) : null}

        <Form<FormValues>
          form={form}
          layout="vertical"
          requiredMark="optional"
          onValuesChange={onValuesChange}
          initialValues={{ type: 'text', protocols: [], mappings: [], priority: 100, weight: 1, max_concurrency: 0, enabled: true }}
        >
          {/* provider */}
          <Section title={t('accounts:steps.provider')} />
          <div style={twoCols}>
            <Form.Item
              name="provider"
              label={t('accounts:form.provider')}
              rules={[{ required: true, message: t('accounts:form.providerRequired') }]}
              extra={
                docsUrl && provider ? (
                  <a href={docsUrl} target="_blank" rel="noreferrer">
                    <LinkOutlined style={{ marginRight: 4 }} />
                    {t('accounts:form.docs', { name: providerLabel(provider) })}
                  </a>
                ) : (
                  t('accounts:form.providerHint')
                )
              }
            >
              <Select
                showSearch
                placeholder={t('accounts:form.provider')}
                options={providerOptions}
                optionFilterProp="searchText"
                optionLabelProp="label"
                listHeight={320}
              />
            </Form.Item>
            <Form.Item
              name="type"
              label={t('accounts:form.type')}
              extra={isEdit ? t('accounts:form.typeLocked') : t('accounts:form.typeExtra')}
              rules={[requiredRule]}
            >
              <Radio.Group optionType="button" buttonStyle="solid" disabled={isEdit} options={typeOptions} />
            </Form.Item>
          </div>
          {provider?.account_types?.length ? (
            <Form.Item
              name="account_type"
              label={t('accounts:form.accountType')}
              extra={t('accounts:form.accountTypeExtra')}
            >
              <Radio.Group
                optionType="button"
                buttonStyle="solid"
                options={provider.account_types.map((a) => ({ label: a.name, value: a.key }))}
              />
            </Form.Item>
          ) : null}

          {/* basics */}
          <Section title={t('accounts:steps.basic')} />
          <div style={twoCols}>
            <Form.Item
              name="name"
              label={t('accounts:form.name')}
              extra={t('accounts:form.nameExtra')}
              rules={[{ ...requiredRule, whitespace: true }, { max: 100 }]}
            >
              <Input placeholder={t('accounts:form.namePlaceholder')} maxLength={100} />
            </Form.Item>
            <Form.Item
              name="base_url"
              label={t('accounts:form.baseUrl')}
              extra={provider?.custom ? t('accounts:form.baseUrlCustomExtra') : t('accounts:form.baseUrlExtra')}
              rules={[
                { ...requiredRule, whitespace: true },
                { pattern: /^https?:\/\/\S+$/i, message: t('accounts:form.baseUrlInvalid') },
              ]}
            >
              <Input className="yz-mono" placeholder="https://api.example.com/v1" />
            </Form.Item>
          </div>
            <Form.Item
              name="api_key"
              label={t('accounts:form.apiKey')}
              extra={
                isEdit && detail.data?.has_key
                  ? t('accounts:form.apiKeyCurrent', { masked: detail.data.api_key_masked })
                  : t('accounts:form.apiKeyExtra')
              }
              rules={isEdit ? [] : [requiredRule]}
            >
              <Input.Password
                autoComplete="new-password"
                placeholder={isEdit ? t('accounts:form.apiKeyEditPlaceholder') : t('accounts:form.apiKeyPlaceholder')}
              />
            </Form.Item>
            <Form.Item
              name="extra_api_keys_text"
              help={pendingKeys && type === 'text' && protocols?.some(p => protocolNames[p]) ? t('common:reason.pendingKeys') : undefined}
              label={t('common:adminExt.extraKeysLabel')}
              extra={
                isEdit && (detail.data?.extra_api_keys_masked?.length ?? 0) > 0
                  ? t('common:adminExt.extraKeysCurrent', {
                      count: detail.data?.extra_api_keys_masked?.length ?? 0,
                      masked: detail.data?.extra_api_keys_masked?.join(', '),
                    })
                  : t('common:adminExt.extraKeysExtra')
              }
            >
              <Input.TextArea
                rows={2}
                className="yz-mono"
                disabled={Boolean(clearExtraKeys)}
                placeholder={'sk-extra-key-1\nsk-extra-key-2'}
              />
            </Form.Item>
            {isEdit && (detail.data?.extra_api_keys_masked?.length ?? 0) > 0 ? (
              <Form.Item name="clear_extra_api_keys" valuePropName="checked" style={{ marginTop: -12 }}>
                <Checkbox>{t('common:adminExt.clearExtraKeys')}</Checkbox>
              </Form.Item>
            ) : null}
            <Form.Item
              name="proxy_url"
              label={t('common:adminExt.proxyUrlLabel')}
              extra={t('common:adminExt.proxyUrlExtra')}
            >
              <Input className="yz-mono" placeholder="http://127.0.0.1:7890" />
            </Form.Item>

          {/* protocols */}
          <Section title={t('accounts:steps.protocols')} />
          <Form.Item
            name="protocols"
            label={t('accounts:form.protocols')}
            extra={t('accounts:form.protocolsExtra')}
            rules={[
              {
                validator: async (_rule, v: Protocol[] | undefined) => {
                  if (!v?.length) throw new Error(t('accounts:form.protocolsRequired'));
                },
              },
            ]}
          >
            <Checkbox.Group style={{ width: '100%' }}>
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 8 }}>
                {protoOpts.map((p) => (
                  <Checkbox
                    key={p}
                    value={p}
                    style={{
                      margin: 0,
                      padding: '6px 12px 6px 10px',
                      border: '1px solid var(--yz-border)',
                      borderRadius: 6,
                      alignItems: 'center',
                    }}
                  >
                    <span style={{ fontWeight: 500 }}>{PROTOCOL_LABELS[p]}</span>
                    <span className="yz-mono" style={{ color: 'var(--yz-text-secondary)', marginLeft: 6, fontSize: 12 }}>
                      {p}
                    </span>
                  </Checkbox>
                ))}
              </div>
            </Checkbox.Group>
          </Form.Item>
          {protoOpts.length === 0 ? (
            <Alert type="warning" showIcon message={t('accounts:form.protocolsNone')} style={{ marginBottom: 16 }} />
          ) : null}

          {type === 'text' && protocols?.includes('openai-responses') && <>
            <Form.Item name="responses_mode" label={t('common:adminExt.responsesMode')} extra={t('common:adminExt.modeHint')}>
              <Select placeholder={t('common:adminExt.legacy')}
                options={[
                  { value: 'legacy', label: t('common:adminExt.legacy') },
                  { value: 'openai', label: 'OpenAI API' },
                  { value: 'magpie', label: 'Magpie' },
                  { value: 'cpa', label: 'CPA' },
                  { value: 'custom', label: t('common:adminExt.otherUpstream') },
                ]} />
            </Form.Item>
            {isEdit && !!detail.data?.responses_features?.length && detail.data.responses_mode === mode && (
              <Form.Item name="clear_response_defaults" valuePropName="checked"
                style={{ marginTop: -8 }} extra={t('common:adminExt.clearResponseDefaultsHint')}>
                <Checkbox>{t('common:adminExt.clearResponseDefaults')}</Checkbox>
              </Form.Item>
            )}
          </>}

          {/* mappings */}
          <Section title={t('accounts:steps.mappings')} />
          <div>
            <Form.Item label={t('accounts:form.mappings')} extra={t('accounts:form.mappingsExtra')} required>
              <Form.List
                name="mappings"
                rules={[
                  {
                    validator: async (_rule, v: ModelMapping[] | undefined) => {
                      const n = v?.length ?? 0;
                      // With pass-through on, an account may legitimately have no explicit mapping.
                      if (n < 1 && !form.getFieldValue('passthrough_models')) throw new Error(t('accounts:form.mappingsMin'));
                      if (n > 100) throw new Error(t('accounts:form.mappingsMax'));
                    },
                  },
                ]}
              >
                {(fields, { add, remove }, { errors }) => (
                  <>
                    {fields.length === 0 ? (
                      <div
                        style={{
                          padding: '18px 12px',
                          textAlign: 'center',
                          color: 'var(--yz-text-secondary)',
                          border: '1px dashed var(--yz-border)',
                          borderRadius: 6,
                          marginBottom: 12,
                          fontSize: 13,
                        }}
                      >
                        {t('accounts:form.mappingsEmpty')}
                      </div>
                    ) : (
                      <div
                        style={{
                          display: 'grid',
                          gridTemplateColumns: '24px 1fr 20px 1fr 32px',
                          columnGap: 8,
                          alignItems: 'start',
                          marginBottom: 4,
                        }}
                      >
                        <span />
                        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                          {t('accounts:form.requestModel')}
                        </Typography.Text>
                        <span />
                        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                          {t('accounts:form.upstreamModel')}
                        </Typography.Text>
                        <span />
                      </div>
                    )}
                    {fields.map((f, idx) => (
                      <div
                        key={f.key}
                        style={{
                          display: 'grid',
                          gridTemplateColumns: '24px 1fr 20px 1fr 32px',
                          columnGap: 8,
                          alignItems: 'start',
                        }}
                      >
                        <span
                          className="yz-mono"
                          style={{ color: 'var(--yz-text-tertiary)', lineHeight: '32px', textAlign: 'right' }}
                        >
                          {idx + 1}
                        </span>
                        <Form.Item
                          name={[f.name, 'request_model']}
                          style={{ marginBottom: 8 }}
                          rules={[
                            { ...requiredRule, whitespace: true },
                            {
                              validator: async (_rule, value: string | undefined) => {
                                const v = (value ?? '').trim();
                                if (!v) return;
                                const all = (form.getFieldValue('mappings') as ModelMapping[] | undefined) ?? [];
                                const dup = all.filter((m) => (m?.request_model ?? '').trim() === v).length > 1;
                                if (dup) throw new Error(t('accounts:form.requestModelDuplicate'));
                              },
                            },
                          ]}
                        >
                          <Input className="yz-mono" placeholder={t('accounts:form.requestModelPlaceholder')} />
                        </Form.Item>
                        <ArrowRightOutlined
                          style={{ color: 'var(--yz-text-tertiary)', lineHeight: '32px', height: 32, justifySelf: 'center' }}
                        />
                        <Form.Item
                          name={[f.name, 'upstream_model']}
                          style={{ marginBottom: 8 }}
                          validateStatus={
                            missingByUpstream[(mappings?.[f.name]?.upstream_model ?? '').trim()] ? 'warning' : undefined
                          }
                          help={(() => {
                            const r = missingByUpstream[(mappings?.[f.name]?.upstream_model ?? '').trim()];
                            if (!r) return undefined;
                            return t(r === 'not_found' ? 'accounts:discover.rowUnavailable' : 'accounts:discover.rowMissing');
                          })()}
                          rules={[{ ...requiredRule, whitespace: true }]}
                        >
                          <Input className="yz-mono" placeholder={t('accounts:form.upstreamModelPlaceholder')} />
                        </Form.Item>
                        <Button type="text" danger icon={<DeleteOutlined />} onClick={() => remove(f.name)} />
                        {type === 'text' && protocols?.includes('openai-responses') && (
                          <Form.Item name={[f.name, 'responses_features']} style={{ gridColumn: '2 / -1', marginBottom: 10 }}>
                            <MappingFeatures decoder={detail.data?.frames_available} paused={saved?.paused_features?.[mappings?.[f.name]?.request_model ?? ""]} mode={mode} inherited={inherited} expired={status?.state === 'expired'}
                              discovered={entry(f.name)} />
                          </Form.Item>
                        )}
                        {type === 'text' && protocols?.some(p => p === 'openai-completions' || p === 'openai-responses') && (
                          <Form.Item name={[f.name, 'reasoning_levels']} style={{ gridColumn: '2 / -1', marginBottom: 10 }}>
                            <MappingReasoning status={status}
                              responses={protocols.includes('openai-responses')
                                ? { mode, inherited, paused: saved?.paused_features?.[mappings?.[f.name]?.request_model ?? ""] , value: mappings?.[f.name]?.responses_features } : undefined}
                              discovered={entry(f.name)} />
                          </Form.Item>
                        )}
                        {type === 'text' && (status || entry(f.name)?.native) &&
                          !protocols?.some(p => p === 'openai-completions' || p === 'openai-responses' || p === 'custom-json') &&
                          <div style={{ gridColumn: '2 / -1', marginBottom: 10 }}>
                            <Declarations entry={entry(f.name)} status={status} />
                          </div>}
                        {saved && saved.mappings?.some(m => m.request_model === mappings?.[f.name]?.request_model && m.upstream_model === mappings?.[f.name]?.upstream_model) &&
                          <div style={{ gridColumn: '2 / -1' }}>
                            <VerifiedEfforts levels={saved.verified_efforts?.[mappings![f.name].request_model]} features={saved.verified_features?.[mappings![f.name].request_model]} />
                    <Observations features={saved.observed_features?.[mappings![f.name].request_model]} />
                          </div>}
                      </div>
                    ))}
                    <Form.ErrorList errors={errors} />
                    <Space style={{ marginTop: 4 }}>
                      <Button
                        icon={<PlusOutlined />}
                        disabled={fields.length >= 100}
                        onClick={() => add({ request_model: '', upstream_model: '', reasoning_levels: [] })}
                      >
                        {t('accounts:form.addMapping')}
                      </Button>
                      {provider?.discover ? (
                        <Button icon={<SearchOutlined />} loading={discoverMut.isPending} onClick={onDiscover}>
                          {t('accounts:form.discover')}
                        </Button>
                      ) : null}
                    </Space>
                  </>
                )}
              </Form.List>
            </Form.Item>
          </div>

          {/* scheduling */}
          <Section title={t('accounts:steps.schedule')} />
          <div>
            <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr 1fr', columnGap: 16 }}>
              <Form.Item
                name="priority"
                label={t('accounts:form.priority')}
                extra={t('accounts:form.priorityExtra')}
                rules={[requiredRule]}
              >
                <InputNumber min={0} max={1000} precision={0} style={{ width: '100%' }} />
              </Form.Item>
              <Form.Item name="weight" label={t('accounts:form.weight')} extra={t('accounts:form.weightExtra')} rules={[requiredRule]}>
                <InputNumber min={1} max={1000} precision={0} style={{ width: '100%' }} />
              </Form.Item>
              <Form.Item
                name="max_concurrency"
                label={t('accounts:form.maxConcurrency')}
                extra={t('accounts:form.maxConcurrencyExtra')}
                rules={[requiredRule]}
              >
                <InputNumber min={0} max={100000} precision={0} style={{ width: '100%' }} />
              </Form.Item>
              <Form.Item
                name="passthrough_models"
                label={t('accounts:form.passthrough')}
                extra={t('accounts:form.passthroughExtra')}
                valuePropName="checked"
              >
                <Switch />
              </Form.Item>
              <Form.Item name="test_model" label={t('accounts:form.testModel')} extra={t('accounts:form.testModelExtra')}>
                <Select
                  allowClear
                  showSearch
                  placeholder={t('accounts:form.testModelPlaceholder')}
                  options={upstreamModels.map((m) => ({ value: m, label: m }))}
                />
              </Form.Item>
            </div>
            {type === 'custom' && (
              <>
                <Form.Item
                  name="endpoints"
                  label={t('accounts:form.endpoints')}
                  extra={t('accounts:form.endpointsExtra')}
                  dependencies={['async_endpoints']}
                  rules={[
                    {
                      validator: async (_, v: string[] | undefined) => {
                        const xs = cleanPaths(v);
                        const as = cleanPaths(form.getFieldValue('async_endpoints') as string[] | undefined);
                        if (!xs.length && !as.length) throw new Error(t('accounts:form.endpointsRequired'));
                        if (xs.some((x) => /[?#\s]/.test(x))) throw new Error(t('accounts:form.endpointsInvalid'));
                        if (xs.some((x) => as.includes(x))) throw new Error(t('accounts:form.endpointsOverlap'));
                      },
                    },
                  ]}
                >
                  <Select mode="tags" tokenSeparators={[',', ' ', '\n']} placeholder={t('accounts:form.endpointsPlaceholder')} open={false} className="yz-mono" />
                </Form.Item>
                <Form.Item
                  name="async_endpoints"
                  label={t('accounts:form.asyncEndpoints')}
                  extra={t('accounts:form.asyncEndpointsExtra')}
                  rules={[
                    {
                      validator: async (_, v: string[] | undefined) => {
                        if (cleanPaths(v).some((x) => /[?#\s]/.test(x))) throw new Error(t('accounts:form.endpointsInvalid'));
                      },
                    },
                  ]}
                >
                  <Select mode="tags" tokenSeparators={[',', ' ', '\n']} placeholder={t('accounts:form.asyncEndpointsPlaceholder')} open={false} className="yz-mono" />
                </Form.Item>
              </>
            )}
            <div style={{ display: 'grid', gridTemplateColumns: '1fr auto', columnGap: 24, alignItems: 'start' }}>
              <Form.Item name="note" label={t('accounts:form.note')}>
                <Input.TextArea rows={2} maxLength={500} showCount placeholder={t('common:common.notePlaceholder')} />
              </Form.Item>
              <Form.Item
                name="enabled"
                label={t('accounts:form.enabled')}
                valuePropName="checked"
                extra={t('accounts:form.enabledExtra')}
              >
                <Switch />
              </Form.Item>
            </div>
          </div>
        </Form>
      </Spin>

      <DiscoverModal
        open={discover.open}
        models={discover.models}
        status={discover.status}
        mapped={mappedNames}
        missing={missingMappings}
        onRemoveMissing={onRemoveMissing}
        onCancel={() => setDiscover({ open: false, models: [] })}
        onConfirm={onDiscoverConfirm}
      />
    </FormDrawer>
  );
}
