import { useState } from 'react';
import { App, Button, Tag } from 'antd';
import { useTranslation } from 'react-i18next';
import { useQuery } from '@tanstack/react-query';
import { protocolNames } from '@/components/ModelCatalog';
import { accountsApi, type ProbeResult } from '@/api';

export function Evidence({ result: r }: { result: ProbeResult }) {
  const { t } = useTranslation('common');
  const code = r.http || r.steps?.find(s => s.http >= 400 && s.stage !== 'control')?.http;
  const hint = code === 401 || code === 403 ? 'auth' : code === 404 || code === 405 ? 'endpoint'
    : code === 429 ? 'limited' : code && code >= 500 ? 'service' : undefined;
  const facts = [r.output_limit && 'outputLimit', r.reported, r.control, hint, r.correction, r.cache_read && 'read', r.cache_write && 'write']
    .filter(Boolean).map(f => t('probe.' + f));
  return <div style={{ fontSize: 12, overflowWrap: 'anywhere' }}>
    {facts.length > 0 && <div>{facts.join(' · ')}</div>}
    {r.steps?.map((s, i) => <span key={i}>
      {i > 0 && ' → '}{['target', 'control'].includes(s.stage) ? t('probe.' + s.stage) : s.stage}
      {' '}{s.http || t('capCheck.reason.network')}
    </span>)}
  </div>;
}

export function ProbeHistory({ account, mapping, running, readOnly }: { account: number; mapping: number; running: boolean; readOnly?: boolean }) {
  const { t } = useTranslation('common');
  const { message } = App.useApp();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState<number>();
  const q = useQuery({ queryKey: ['admin', 'probe-history', account, mapping],
    queryFn: () => accountsApi.probeHistory(account, mapping), enabled: open && !running, staleTime: 0 });
  const retry = async (id: number) => {
    setBusy(id);
    try {
      const { ok } = await accountsApi.retryCleanup(account, mapping, id);
      if (ok) message.success(t('probe.cleaned'));
      else message.warning(t('capCheck.cleanup'));
    } catch { /* The HTTP client reports failed requests. */ }
    finally { setBusy(undefined); void q.refetch(); }
  };
  return <details onToggle={e => setOpen(e.currentTarget.open)}>
    <summary style={{ cursor: 'pointer' }}>{t('probe.history')}</summary>
    <div style={{ overflow: 'auto', maxHeight: 300 }}>
      {running || q.isFetching ? '…' : q.isError ? t('probe.failed') : !q.data?.length ? '—' : q.data.map(row => {
        const effort = row.kind.startsWith('effort/');
        const r = row.result;
        const [, protocol, level] = row.kind.split('/');
        const name = effort ? [protocolNames[protocol] ?? protocol, level].join(' · ') : row.kind === 'function' ? 'Responses' : t('adminExt.cap_' + row.kind);
        return <div key={row.id} style={{ borderBottom: '1px solid var(--yz-border)', paddingBlock: 8 }}>
          <strong>{name}</strong> · Key {row.key_index + 1} · {new Date(row.created_at).toLocaleString()}
          <div>
            {row.stale && <Tag>{t('probe.stale')}</Tag>}
            {effort ? t('effortCheck.' + r.reason) : r.reason === 'downloadRestricted' ? t('capCheck.downloadRestricted')
              : r.status === 'verified' ? t('capCheck.proof.' + row.kind) : r.reason !== 'cleanup' && t('capCheck.reason.' + r.reason)}
            {r.cleanup_failed && <Tag color="orange" style={{ whiteSpace: 'normal', overflowWrap: 'anywhere', maxWidth: '100%' }}>{t('capCheck.cleanup')}</Tag>}
            {row.attempts > 0 && !r.cleanup_failed && <Tag color="green">{t('probe.cleaned')}</Tag>}
            {!readOnly && row.retry && <Button size="small" loading={busy === row.id} disabled={!!busy} onClick={() => retry(row.id)}>
              {t('probe.retry')} ({row.attempts}/5)
            </Button>}
          </div>
          <Evidence result={r} />
        </div>;
      })}
    </div>
  </details>;
}
