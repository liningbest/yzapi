import { Evidence, ProbeHistory } from './ProbeDetails';
import { useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Checkbox, Modal, Progress, Select, Space, Table, Tag, Tooltip, Typography } from 'antd';
import { useTranslation } from 'react-i18next';
import { useQueryClient } from '@tanstack/react-query';
import { accountsApi, committedResult, type CapabilityCheck, type NormalizedError } from '@/api';
import type { Account, ModelMapping } from '@/types';
import { featureOptions, inheritsFeatures } from './MappingFeatures';

type Result = CapabilityCheck['result'];
type Row = { kind: string; results: Result[]; status: Result['status'] | 'pending'; active: boolean; change?: boolean };
const kinds = ['function', ...featureOptions, 'image', 'cache_read', 'persistent_turns'];

export default function CapabilityDialog({ account, mapping, onClose }: {
  account: Account; mapping: ModelMapping; onClose: () => void;
}) {
  const { t } = useTranslation('common');
  const { message } = App.useApp();
  const qc = useQueryClient();
  const [phase, setPhase] = useState<'idle' | 'running' | 'done' | 'saving' | 'error'>('idle');
  const [only, setOnly] = useState<string>();
  const selectedKinds = only ? [only] : kinds;
  const [results, setResults] = useState<Record<string, Result[]>>({});
  const [revision, setRevision] = useState('');
  const [enabled, setEnabled] = useState<string[]>([]);
  const [listed, setListed] = useState<string[]>([]);
  const [selected, setSelected] = useState<string[]>([]);
  const [current, setCurrent] = useState('');
  const [error, setError] = useState('');
  const controller = useRef<AbortController>();
  useEffect(() => () => controller.current?.abort(), []);

  const count = Math.max(1, account.key_count ?? 1);
  const patch = inheritsFeatures(mapping.responses_features) && (!account.responses_mode || !account.responses_features?.length || !!mapping.responses_features?.length);
  const running = phase === 'running';
  const saving = phase === 'saving';
  const label = (kind: string) => kind === 'function' ? 'Responses' : t(`adminExt.cap_${kind}`);
  const rows: Row[] = selectedKinds.map(kind => {
    const list = results[kind] ?? [];
    const active = enabled.includes(kind);
    const status = list.length < count ? 'pending' : list.every(x => x.status === list[0].status) ? list[0].status : 'unknown';
    const change = kind === 'function' || list.some(x => !x.proof) ? undefined : status === 'verified' && (!active || !listed.includes(kind)) ? true :
      status === 'unsupported' && active ? false : undefined;
    return { kind, results: list, active, status, change };
  });
  const checks = Object.values(results).flat();
  const changes = rows.filter(row => row.change !== undefined && selected.includes(row.kind));

  const willEnable = (kind: string) => changes.find(row => row.kind === kind)?.change ?? enabled.includes(kind);

  const run = async () => {
    if (controller.current || !mapping.id) return;
    const ac = new AbortController();
    controller.current = ac;
    setPhase('running');
    setResults({});
    setEnabled([]);
    setListed([]);
    setRevision('');
    setError('');
    setSelected([]);
    let rev = '';
    try {
      for (const kind of selectedKinds) {
        const list: Result[] = [];
        for (let key = 0; key < count; key++) {
          setCurrent(`${label(kind)} · Key ${key + 1}/${count}`);
          try {
            const check = await accountsApi.checkCapability(account.id, mapping.id, kind, key, rev, ac.signal);
            if (ac.signal.aborted) return;
            if (!check.revision || check.key_count !== count || (rev && check.revision !== rev)) {
              setError(t('capCheck.stale'));
              setPhase('error');
              return;
            }
            rev = check.revision;
            setRevision(rev);
            setEnabled(check.enabled);
            setListed(check.listed ?? check.enabled);
            list.push(check.result);
          } catch (e) {
            if (ac.signal.aborted) return;
            const status = (e as NormalizedError).status;
            if (status === 429 && (e as NormalizedError).code === 'probe_busy') {
              setError(t('capCheck.busy'));
              setPhase('error');
              return;
            }
            if (status && status < 500 && status !== 429) throw e;
            list.push({ status: 'unknown', reason: 'network', http: status });
          }
          setResults(prev => ({ ...prev, [kind]: [...list] }));
        }
        // A positive probe must not preselect a change to an operator's deny.
        const manual = !inheritsFeatures(mapping.responses_features) || !!account.responses_features?.length ||
          mapping.responses_features?.includes('-' + kind);
        if (!manual && list.every(item => item.status === 'verified' && item.reason !== 'downloadRestricted')) setSelected(prev => [...prev, kind]);
      }
      setPhase('done');
    } catch (e) {
      const err = e as NormalizedError;
      setError(err.status === 409 ? t('capCheck.stale') : err.message);
      setPhase('error');
    } finally {
      controller.current = undefined;
      for (const queryKey of [['admin', 'accounts'], ['admin', 'account', account.id], ['user', 'models']]) {
        void qc.invalidateQueries({ queryKey });
      }
    }
  };

  const save = async () => {
    if (!mapping.id || phase !== 'done' || !changes.length) return;
    setPhase('saving');
    try {
      await accountsApi.applyCapabilities(account.id, mapping.id, revision,
        Object.fromEntries(changes.map(row => [row.kind, row.change!])),
        Object.fromEntries(changes.map(row => [row.kind, row.results.map(x => x.proof!)])));
      message.success(t('capCheck.saved'));
    } catch (e) {
      if (!committedResult(e)) {
        if ((e as NormalizedError).status === 409) {
          setError(t('capCheck.stale'));
          setPhase('error');
        } else setPhase('done');
        return;
      }
    }
    void qc.invalidateQueries({ queryKey: ['admin', 'accounts'] });
    void qc.invalidateQueries({ queryKey: ['admin', 'account', account.id] });
    void qc.invalidateQueries({ queryKey: ['user', 'models'] });
    void qc.invalidateQueries({ queryKey: ['admin', 'models'] });
    onClose();
  };

  const close = () => {
    if (saving) return;
    controller.current?.abort();
    onClose();
  };
  return (
    <Modal open centered styles={{ body: { maxHeight: 'calc(100dvh - 160px)', overflowY: 'auto' } }} title={t('capCheck.title')} width={795} onCancel={close} maskClosable={false} closable={!saving}
      footer={<Space wrap>
        <Button onClick={close} disabled={saving}>{t(running ? 'capCheck.stop' : 'capCheck.close')}</Button>
        {!running && <Button onClick={run} disabled={saving} type={phase === 'done' ? 'default' : 'primary'}>
          {t(phase === 'idle' ? 'capCheck.start' : 'capCheck.retry')}
        </Button>}
        {(phase === 'done' || saving) && <Button type="primary" disabled={!changes.length} loading={saving} onClick={save}>
          {t('capCheck.apply', { count: changes.length })}
        </Button>}
      </Space>}>
      <div style={{ display: 'grid', gridTemplateColumns: 'minmax(0, 1fr)', gap: 10 }}>
        <Typography.Text strong style={{ overflowWrap: 'anywhere' }}>
          {account.name} · {mapping.request_model} → {mapping.upstream_model}
        </Typography.Text>
        {!running && !saving && <Select allowClear placeholder={t('probe.all')} value={only} onChange={value => {
            setOnly(value); setPhase('idle'); setSelected([]); setResults({}); setRevision(''); setError('');
          }}
          options={kinds.map(value => ({ value, label: label(value) }))} />}
        {!running && !saving && <Alert type="warning" showIcon message={t('capCheck.cost', { count, total: count * selectedKinds.length })}
          description={t('capCheck.scope') + ' ' + t('probe.notice')} />}
        {mapping.id && <ProbeHistory account={account.id} mapping={mapping.id} running={running} />}
      {error && <Alert showIcon type="error" message={error} />}
        {running && <div>{current}
          <Progress percent={Math.floor(100 * checks.length / (count * selectedKinds.length))} size="small" />
        </div>}
        {phase !== 'idle' && <Table<Row> size="small" rowKey="kind" dataSource={rows} pagination={false}
          scroll={{ x: 625 }}
          columns={[
            { title: t('capCheck.capability'), width: 155, render: (_, r) => label(r.kind) },
            { title: t('capCheck.result'), width: 135, render: (_, r) =>
              <Tag color={({ verified: 'success', unsupported: 'error', unknown: 'warning', pending: 'default' })[r.status]}>
                {t(`capCheck.${r.status}`)}
              </Tag> },
            { title: t('capCheck.evidence'), render: (_, r) => {
              const mixed = new Set(r.results.map(x => x.status)).size > 1;
              const describe = (x: Result) => [x.http && `HTTP ${x.http}`, x.reason === 'downloadRestricted' ? t('capCheck.downloadRestricted') :
                x.status === 'verified' ? t(`capCheck.proof.${r.kind}`) :
                (x.reason !== 'cleanup' && t(`capCheck.reason.${x.reason}`)), x.cleanup_failed && t('capCheck.cleanup')].filter(Boolean).join(' · ');
              return r.results.length ? <Tooltip title={<div style={{ maxHeight: 260, overflow: 'auto' }}>
                {r.results.map((x, i) => <div key={i}>Key {i + 1} · {describe(x)}<Evidence result={x} /></div>)}</div>}>
                <div><Typography.Text style={{ fontSize: 12 }}>{mixed ? t('capCheck.mixed') : describe(r.results.find(x => x.reason === 'downloadRestricted') ?? r.results[0])}</Typography.Text><Evidence result={r.results[0]} /></div>
              </Tooltip> : '—';
            } },
            { title: t('capCheck.change'), width: 152, render: (_, r) => {
              if (!revision || !featureOptions.includes(r.kind)) return '—';
              if (r.change === undefined || phase === 'error') return t(r.active ? 'capCheck.keepOn' : 'capCheck.keepOff');
              return <Checkbox checked={selected.includes(r.kind)} disabled={phase !== 'done'}
                onChange={e => setSelected(prev => e.target.checked ? [...prev, r.kind] : prev.filter(k => k !== r.kind))}>
                {t(r.change ? r.active ? 'capCheck.list' : 'capCheck.enable' : 'capCheck.disable')}
              </Checkbox>;
            } },
          ]} />}
        {checks.some(r => r.cleanup_failed) && <Alert type="warning" showIcon message={t('capCheck.cleanup')} />}
        {phase === 'done' && willEnable('server_video') && willEnable('files') &&
          <Alert type="info" showIcon message={t('adminExt.serverVideoHint')} />}
        {phase !== 'error' && <Typography.Text type="secondary">{t('capCheck.review')} {t(patch ? 'capCheck.patchHint' : 'capCheck.fullHint')}</Typography.Text>}
      </div>
    </Modal>
  );
}
