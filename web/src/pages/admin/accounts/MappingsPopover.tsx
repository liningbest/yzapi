import { useState } from 'react';
import { App, Button, Dropdown, Input, Popconfirm, Popover, Space, Tooltip, Typography } from 'antd';
import {
  ArrowRightOutlined,
  CheckOutlined,
  CloseOutlined,
  DeleteOutlined,
  EditOutlined,
  PlusOutlined,
  ThunderboltOutlined,
  DatabaseOutlined,
} from '@ant-design/icons';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { isWriteAdmin, useAuthStore } from '@/stores/auth';
import CapabilityDialog from './CapabilityDialog';
import MappingFeatures from './MappingFeatures';
import EffortDialog from './EffortDialog';
import { ProbeHistory } from './ProbeDetails';
import { Declarations, Observations, VerifiedEfforts, protocolNames } from '@/components/ModelCatalog';
import MappingReasoning from './MappingReasoning';
import { accountsApi } from '@/api';
import type { NormalizedError } from '@/api';
import { NeutralTag } from '@/components';
import type { Account, AccountTestResult, ModelMapping, CacheCheckResult } from '@/types';

interface Props {
  account: Account;
}

type Row = ModelMapping & { key: string };

type LatencyState =
  | { status: 'idle' }
  | { status: 'testing' }
  | { status: 'ok'; ms: number }
  | { status: 'skipped'; message: string }
  | { status: 'fail'; message: string };

/** Clickable "N models" tag that opens an editable mapping table with per-model latency tests. */
export default function MappingsPopover({ account }: Props) {
  const { t } = useTranslation(['accounts', 'common']);
  const { message, modal } = App.useApp();
  const qc = useQueryClient();
  const canWrite = useAuthStore((s) => isWriteAdmin(s.user));
  const [open, setOpen] = useState(false);
  const [effortTarget, setEffortTarget] = useState<ModelMapping | null>(null);
  const [checking, setChecking] = useState<ModelMapping | null>(null);
  const [editing, setEditing] = useState<string | null>(null);
  const [draft, setDraft] = useState<ModelMapping>({ request_model: '', upstream_model: '' });
  const [adding, setAdding] = useState(false);
  const [latency, setLatency] = useState<Record<string, LatencyState>>({});

  const responses = account.protocols.includes('openai-responses')
    ? { mode: account.responses_mode, inherited: account.responses_features } : undefined;
  const showEfforts = account.type === 'text' && account.protocols.some(p => p === 'openai-completions' || p === 'openai-responses');
  const rows: Row[] = (account.mappings ?? []).map((m, i) => ({ ...m, key: m.id ? String(m.id) : `${m.request_model}-${i}` }));

  const saveMut = useMutation({
    mutationFn: (mappings: ModelMapping[]) => accountsApi.updateMappings(account.id, mappings),
    onSuccess: () => {
      message.success(t('accounts:mappings.saved'));
      setEditing(null);
      setAdding(false);
      void qc.invalidateQueries({ queryKey: ['admin', 'accounts'] });
      void qc.invalidateQueries({ queryKey: ['admin', 'account', account.id] });
      void qc.invalidateQueries({ queryKey: ['user', 'models'] });
      void qc.invalidateQueries({ queryKey: ['admin', 'models'] });
    },
  });

  const testOne = async (m: ModelMapping) => {
    const k = m.upstream_model;
    setLatency((s) => ({ ...s, [k]: { status: 'testing' } }));
    try {
      const r: AccountTestResult = await accountsApi.testModel(account.id, m.upstream_model);
      setLatency((s) => ({
        ...s,
        [k]: r.skipped
          ? { status: 'skipped', message: r.message }
          : r.ok
            ? { status: 'ok', ms: r.latency_ms }
            : { status: 'fail', message: r.message },
      }));
    } catch (e) {
      setLatency((s) => ({ ...s, [k]: { status: 'fail', message: (e as NormalizedError).message } }));
    }
  };

  const [native, setNative] = useState<Record<string, LatencyState & { kind: string; detail?: string }>>({});
  const renderNative = (row: ModelMapping) => {
    if (account.type !== 'text' || !account.protocols.includes('openai-responses')) return null;
    const id = JSON.stringify([row.request_model, row.upstream_model]);
    const result = native[id];
    const kinds = ['function', 'audio', 'video', 'server_video', 'codex_persistent'];
    const name = (kind: string) => kind === 'function' ? 'Responses' : t(`common:adminExt.cap_${kind}`);
    const hint = (kind: string) => t(kind === 'server_video' ? 'common:adminExt.serverVideoProbe'
      : kind === 'function' ? 'common:adminExt.nativeProbeHint' : 'common:adminExt.probeScope');
    const probe = async (kind: string) => {
      setNative(s => ({ ...s, [id]: { kind, status: 'testing' } }));
      try {
        const r = await accountsApi.testModel(account.id, row.upstream_model, true, kind);
        setNative(s => ({ ...s, [id]: r.ok
          ? { kind, status: 'ok', ms: r.latency_ms, detail: r.message }
          : { kind, status: 'fail', message: r.message } }));
      } catch (e) {
        setNative(s => ({ ...s, [id]: { kind, status: 'fail', message: (e as NormalizedError).message } }));
      }
    };
    const run = (kind: string) => {
      if (kind === 'server_video') {
        modal.confirm({
          title: name(kind),
          content: hint(kind),
          onOk: () => { void probe(kind); },
          afterClose: () => setOpen(true),
        });
      } else void probe(kind);
    };
    const kind = result?.kind ?? 'function';
    const label = name(kind);
    const ok = result?.status === 'ok';
    const fail = result?.status === 'fail';
    const testing = result?.status === 'testing';
    return (
      <div>
        {row.id && <Button size="small" type="link" style={{ paddingInline: 0, fontSize: 12 }}
          disabled={testing || !!editing || adding || saveMut.isPending}
          onClick={() => { setChecking(row); setOpen(false); }}>
          {t('common:capCheck.title')}
        </Button>}
        <br />
        <Tooltip title={fail ? result.message : ok && kind === 'server_video' ? result.detail : hint(kind)}>
          <Button type="link" size="small" danger={fail} style={{ paddingInline: 0, fontSize: 12 }}
            loading={testing} onClick={() => run(kind)}>
            {ok ? `${label} ✓ ${result.ms} ms` : fail ? `${label} · ${t('common:adminExt.nativeFailed')}`
              : testing ? label : t('common:adminExt.nativeProbe')}
          </Button>
        </Tooltip>
        <Dropdown trigger={['click']} menu={{
          items: kinds.map(key => ({ key, label: <Tooltip title={hint(key)}>{name(key)}</Tooltip> })),
          onClick: ({ key }) => run(key),
        }}>
          <Button size="small" type="link" disabled={testing}>{t('common:adminExt.probeMore')} ▾</Button>
        </Dropdown>
      </div>
    );
  };

  const [cache, setCache] = useState<Record<string, { status: 'testing' | 'hit' | 'miss' | 'fail'; message?: string; detail?: string }>>({});
  const cacheOne = async (m: ModelMapping) => {
    const k = m.upstream_model;
    setCache((s) => ({ ...s, [k]: { status: 'testing' } }));
    try {
      const r: CacheCheckResult = await accountsApi.cacheCheck(account.id, m.upstream_model);
      const detail = r.second
        ? t('accounts:mappings.cacheDetail', { prompt: r.second.prompt_tokens, cached: r.second.cached_tokens, ms: r.second.latency_ms })
        : undefined;
      setCache((s) => ({ ...s, [k]: r.ok ? { status: r.hit ? 'hit' : 'miss', message: r.message, detail } : { status: 'fail', message: r.message } }));
    } catch (e) {
      setCache((s) => ({ ...s, [k]: { status: 'fail', message: (e as NormalizedError).message } }));
    }
  };
  const renderCache = (m: ModelMapping) => {
    const st = cache[m.upstream_model];
    if (!st || st.status === 'testing') return null;
    const tone = st.status === 'hit' ? 'success' : st.status === 'miss' ? 'warning' : 'danger';
    const label = st.status === 'hit' ? t('accounts:mappings.cacheHit') : st.status === 'miss' ? t('accounts:mappings.cacheMiss') : t('accounts:mappings.cacheFail');
    return (
      <Tooltip title={[st.message, st.detail].filter(Boolean).join(' · ')}>
        <span>
          <NeutralTag tone={tone}>{label}</NeutralTag>
        </span>
      </Tooltip>
    );
  };

  const testAll = async () => {
    for (const m of rows) {
      // sequential to avoid hammering the upstream
      // eslint-disable-next-line no-await-in-loop
      await testOne(m);
    }
  };

  const commit = (next: ModelMapping[]) => {
    if (next.length === 0) {
      message.warning(t('accounts:mappings.lastOne'));
      return;
    }
    saveMut.mutate(next.map(({ request_model, upstream_model, responses_features, reasoning_levels }) => ({ request_model, upstream_model, responses_features, reasoning_levels })));
  };

  const startEdit = (r: Row) => {
    setAdding(false);
    setEditing(r.key);
    setDraft({ request_model: r.request_model, upstream_model: r.upstream_model, responses_features: r.responses_features, reasoning_levels: r.reasoning_levels });
  };

  const saveEdit = (r: Row) => {
    const rq = draft.request_model.trim();
    if (!rq) return;
    commit(rows.map((x) => (x.key === r.key ? { request_model: rq, upstream_model: draft.upstream_model.trim() || rq, responses_features: draft.responses_features, reasoning_levels: draft.reasoning_levels } : x)));
  };

  const saveAdd = () => {
    const rq = draft.request_model.trim();
    if (!rq) return;
    commit([...rows, { request_model: rq, upstream_model: draft.upstream_model.trim() || rq, responses_features: draft.responses_features, reasoning_levels: draft.reasoning_levels ?? [] }]);
  };

  const remove = (r: Row) => commit(rows.filter((x) => x.key !== r.key));

  const renderLatency = (m: ModelMapping) => {
    const st = latency[m.upstream_model] ?? { status: 'idle' };
    switch (st.status) {
      case 'testing':
        return (
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            …
          </Typography.Text>
        );
      case 'ok':
        return (
          <span className="yz-status">
            <i className="yz-dot" style={{ background: st.ms < 1500 ? 'var(--yz-success)' : 'var(--yz-warning)' }} />
            <span className="yz-mono">{t('accounts:mappings.ok', { ms: st.ms })}</span>
          </span>
        );
      case 'skipped':
        return (
          <Tooltip title={st.message}>
            <span className="yz-status" style={{ color: 'var(--yz-text-secondary)', cursor: 'help' }}>
              <i className="yz-dot" style={{ background: 'var(--yz-text-tertiary)' }} />
              {t('accounts:mappings.skipped')}
            </span>
          </Tooltip>
        );
      case 'fail':
        return (
          <Tooltip title={st.message}>
            <span className="yz-status" style={{ color: 'var(--yz-danger)', cursor: 'help' }}>
              <i className="yz-dot" style={{ background: 'var(--yz-danger)' }} />
              {t('accounts:mappings.failed')}
            </span>
          </Tooltip>
        );
      default:
        return (
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            -
          </Typography.Text>
        );
    }
  };

  const cell: React.CSSProperties = { padding: '6px 10px', borderBottom: '1px solid var(--yz-border)', verticalAlign: 'middle' };
  const head: React.CSSProperties = { ...cell, fontSize: 12, fontWeight: 500, color: 'var(--yz-text-secondary)', background: 'var(--yz-bg)' };

  const editorRow = (key: string, onSave: () => void, onCancel: () => void) => (
    <tr key={key}>
      <td style={cell}>
        <Input
          size="small"
          className="yz-mono"
          value={draft.request_model}
          autoFocus
          placeholder={t('accounts:form.requestModelPlaceholder')}
          onChange={(e) => setDraft((d) => ({ ...d, request_model: e.target.value }))}
          onPressEnter={onSave}
        />
      </td>
      <td style={{ ...cell, textAlign: 'center', width: 28 }}>
        <ArrowRightOutlined style={{ color: 'var(--yz-text-tertiary)', fontSize: 11 }} />
      </td>
      <td style={cell} colSpan={2}>
        <Input
          size="small"
          className="yz-mono"
          value={draft.upstream_model}
          placeholder={t('accounts:form.upstreamModelPlaceholder')}
          onChange={(e) => setDraft((d) => ({ ...d, upstream_model: e.target.value }))}
          onPressEnter={onSave}
        />
        {responses && (
          <MappingFeatures {...responses} decoder={account.frames_available} paused={account.paused_features?.[draft.request_model]} expired={account.catalog_status?.state === 'expired'} discovered={account.discovered_reasoning?.[draft.upstream_model.trim() || draft.request_model.trim()]}
            value={draft.responses_features} onChange={features => setDraft(d => ({ ...d, responses_features: features }))} />
        )}
        {!showEfforts && account.catalog_status && <Declarations status={account.catalog_status}
          entry={account.discovered_reasoning?.[draft.upstream_model?.trim() || draft.request_model?.trim()]} />}
        {showEfforts && <MappingReasoning status={account.catalog_status} value={draft.reasoning_levels}
          responses={responses && { ...responses, paused: account.paused_features?.[draft.request_model], value: draft.responses_features }}
          discovered={account.discovered_reasoning?.[draft.upstream_model.trim() || draft.request_model.trim()]}
          onChange={levels => setDraft(d => ({ ...d, reasoning_levels: levels }))} />}
      </td>
      <td style={{ ...cell, whiteSpace: 'nowrap' }}>
        <Space size={0}>
          <Button type="text" size="small" icon={<CheckOutlined />} loading={saveMut.isPending} onClick={onSave} />
          <Button type="text" size="small" icon={<CloseOutlined />} onClick={onCancel} />
        </Space>
      </td>
    </tr>
  );

  const content = (
    <div style={{ width: 'min(640px, calc(100vw - 56px))' }}>
      <div style={{ maxHeight: 'min(360px, 55dvh)', overflow: 'auto', border: '1px solid var(--yz-border)', borderRadius: 6 }}>
        <table className="yz-mapping-table" style={{ width: '100%', minWidth: canWrite ? 610 : 480, borderCollapse: 'collapse', fontSize: 13 }}>
          <thead>
            <tr>
              <th style={{ ...head, textAlign: 'left', width: 155 }}>{t('accounts:form.requestModel')}</th>
              <th style={{ ...head, width: 28 }} />
              <th style={{ ...head, textAlign: 'left' }}>{t('accounts:form.upstreamModel')}</th>
              <th style={{ ...head, textAlign: 'left', width: 110 }}>{t('accounts:mappings.latency')}</th>
              {canWrite && <th style={{ ...head, textAlign: 'left', width: 120 }}>{t('accounts:columns.actions')}</th>}
            </tr>
          </thead>
          <tbody>
            {rows.length === 0 && !adding ? (
              <tr>
                <td colSpan={canWrite ? 5 : 4} style={{ ...cell, textAlign: 'center', color: 'var(--yz-text-tertiary)' }}>
                  {t('accounts:mappings.empty')}
                </td>
              </tr>
            ) : null}
            {rows.map((r) =>
              editing === r.key ? (
                editorRow(r.key, () => saveEdit(r), () => setEditing(null))
              ) : (
                <tr key={r.key}>
                  <td style={cell}>
                    <Typography.Text className="yz-mono" copyable={{ tooltips: [t('accounts:mappings.copyName'), t('common:action.copied')] }}>
                      {r.request_model}
                    </Typography.Text>
                  </td>
                  <td style={{ ...cell, textAlign: 'center' }}>
                    <ArrowRightOutlined style={{ color: 'var(--yz-text-tertiary)', fontSize: 11 }} />
                  </td>
                  <td style={cell}>
                    <span className="yz-mono" style={{ color: 'var(--yz-text-secondary)' }}>
                      {r.upstream_model}
                    </span>
                    {responses && <MappingFeatures {...responses} decoder={account.frames_available} paused={account.paused_features?.[r.request_model]} expired={account.catalog_status?.state === 'expired'} discovered={account.discovered_reasoning?.[r.upstream_model || r.request_model]} value={r.responses_features} />}
                    {!showEfforts && account.catalog_status && <Declarations status={account.catalog_status}
                      entry={account.discovered_reasoning?.[r.upstream_model?.trim() || r.request_model?.trim()]} />}
                    {showEfforts && <MappingReasoning status={account.catalog_status} value={r.reasoning_levels}
                      responses={responses && { ...responses, paused: account.paused_features?.[r.request_model], value: r.responses_features }}
                      discovered={account.discovered_reasoning?.[r.upstream_model || r.request_model]} />}
                    <VerifiedEfforts levels={account.verified_efforts?.[r.request_model]} features={account.verified_features?.[r.request_model]} />
                    <Observations features={account.observed_features?.[r.request_model]} />
                    {!canWrite && r.id && account.type === 'text' && !account.protocols.includes('custom-json') &&
                      account.protocols.some(p => protocolNames[p]) &&
                      <ProbeHistory account={account.id} mapping={r.id} running={false} readOnly />}
                    {canWrite && renderNative(r)}
                    {canWrite && r.id && account.type === 'text' && !account.protocols.includes('custom-json') &&
                      account.protocols.some(p => protocolNames[p]) &&
                      <Button size="small" type="link" onClick={() => { setEffortTarget(r); setOpen(false); }}>
                        {t('common:effortCheck.title')}
                      </Button>}
                  </td>
                  <td style={cell}>
                    <Space size={4}>
                      {renderLatency(r)}
                      {renderCache(r)}
                    </Space>
                  </td>
                  {canWrite && <td style={{ ...cell, whiteSpace: 'nowrap' }}>
                    <Space size={0}>
                      <Tooltip title={t('accounts:mappings.test')}>
                        <Button
                          type="text"
                          size="small"
                          icon={<ThunderboltOutlined />}
                          loading={latency[r.upstream_model]?.status === 'testing'}
                          onClick={() => void testOne(r)}
                        />
                      </Tooltip>
                      <Tooltip title={t('accounts:mappings.cacheCheck')}>
                        <Button
                          type="text"
                          size="small"
                          icon={<DatabaseOutlined />}
                          loading={cache[r.upstream_model]?.status === 'testing'}
                          onClick={() => void cacheOne(r)}
                        />
                      </Tooltip>
                      <Tooltip title={t('accounts:mappings.edit')}>
                        <Button type="text" size="small" icon={<EditOutlined />} onClick={() => startEdit(r)} />
                      </Tooltip>
                      <Popconfirm
                        title={t('accounts:mappings.delete')}
                        description={t('accounts:mappings.deleteConfirm', { name: r.request_model })}
                        okButtonProps={{ danger: true }}
                        onConfirm={() => remove(r)}
                      >
                        <Tooltip title={t('accounts:mappings.delete')}>
                          <Button type="text" size="small" danger icon={<DeleteOutlined />} />
                        </Tooltip>
                      </Popconfirm>
                    </Space>
                  </td>}
                </tr>
              ),
            )}
            {adding ? editorRow('__new', saveAdd, () => setAdding(false)) : null}
          </tbody>
        </table>
      </div>
      {canWrite && <div style={{ display: 'flex', justifyContent: 'space-between', marginTop: 10 }}>
        <Button
          size="small"
          icon={<PlusOutlined />}
          disabled={rows.length >= 100 || adding}
          onClick={() => {
            setEditing(null);
            setDraft({ request_model: '', upstream_model: '' });
            setAdding(true);
          }}
        >
          {t('accounts:mappings.add')}
        </Button>
        <Button size="small" icon={<ThunderboltOutlined />} disabled={rows.length === 0} onClick={() => void testAll()}>
          {t('accounts:mappings.testAll')}
        </Button>
      </div>}
    </div>
  );

  return (
    <>
      <Popover
        title={
          <span>
            {t('accounts:mappings.title')}
            <Typography.Text type="secondary" style={{ fontSize: 12, marginLeft: 8 }}>
              {account.name}
            </Typography.Text>
          </span>
        }
        trigger="click"
        placement="bottom"
        autoAdjustOverflow
        arrow={false}
        align={{ offset: [0, 0], overflow: { adjustX: true, adjustY: true, shiftX: true, shiftY: true } }}
        styles={{ root: { maxWidth: 'calc(100vw - 24px)', overflowWrap: 'anywhere' },
          body: { maxHeight: 'calc(100dvh - 32px)', overflowY: 'auto' } }}
        open={open}
        onOpenChange={(v) => {
          setOpen(v);
          if (!v) {
            setEditing(null);
            setAdding(false);
          }
        }}
        content={content}
        destroyTooltipOnHide
      >
        <NeutralTag style={{ cursor: 'pointer' }}>{t('accounts:modelsCount', { count: rows.length })}</NeutralTag>
      </Popover>
      {effortTarget && canWrite && <EffortDialog account={account} mapping={effortTarget}
        onClose={() => { setEffortTarget(null); setOpen(true); }} />}
      {checking && canWrite && <CapabilityDialog account={account} mapping={checking}
        onClose={() => { setChecking(null); setOpen(true); }} />}
    </>
  );
}
