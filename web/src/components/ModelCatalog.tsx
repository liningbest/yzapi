import { useTranslation } from 'react-i18next';
import type { CatalogStatus, NativeCapabilities, ReasoningInfo } from '@/types';

export function catalogInterval(status?: CatalogStatus) {
  if (!status) return false;
  return status.state === 'pending' || status.state === 'refreshing' ? 2500 : 60000;
}

export function CatalogState({ status, declared, unreported }: { status?: CatalogStatus; declared: boolean; unreported?: boolean }) {
  const { t } = useTranslation('common');
  if (!status) return null;
  // Saved mappings can differ from the model currently shown in the editor.
  const state = status.state === 'ready' || status.state === 'undeclared'
    ? (declared ? 'ready' : 'undeclared')
    : status.state;
  const stamp = status.fetched_at && new Date(status.fetched_at).toLocaleString();
  return <span style={{ color: state === 'failed' || state === 'expired' ? 'var(--ant-color-warning)' : 'var(--yz-text-secondary)' }}>
    {!(unreported && state === 'undeclared') && ' · ' + t('catalog.' + state)}{stamp && ' · ' + t('catalog.last') + ' ' + stamp}
  </span>;
}

export function NativeCatalog({ info, status }: { info?: NativeCapabilities; status?: CatalogStatus }) {
  const { t } = useTranslation('common');
  const labels = info && [
    protocolNames[info.protocol],
    ...(info.thinking ? [t('catalog.thinking')] : []),
    ...(info.levels ?? []),
    ...(info.scoped && !info.levels?.length ? [t('catalog.noLevels')] : []),
    ...(info.features ?? []).map(f => t('catalog.' + f)),
  ];
  return <div style={{ fontSize: 12, lineHeight: 1.8, overflowWrap: 'anywhere' }}>
    {t(info ? 'effortCheck.declared' : 'catalog.native')}{labels && ' · ' + labels.join(' · ')}
    <CatalogState declared={!!info} status={status} />
  </div>;
}

export const protocolNames: Record<string, string> = {
  'openai-completions': 'Chat', 'openai-responses': 'Responses',
  'anthropic-messages': 'Messages', 'gemini-generate': 'Gemini',
};

export function Declarations({ entry, status }: { entry?: ReasoningInfo; status?: CatalogStatus }) {
  const rows = entry?.declarations ? Object.values(entry.declarations) : entry?.native ? [entry.native] : [];
  if (!rows.length) return status ? <NativeCatalog status={status} /> : null;
  return <>{rows.map((info, i) => <NativeCatalog key={info.protocol} info={info} status={i === 0 ? status : undefined} />)}</>;
}

export function Observations({ features }: { features?: string[] }) {
  const { t } = useTranslation('common');
  if (!features?.length) return null;
  return <div style={{ fontSize: 12, overflowWrap: 'anywhere', color: 'var(--yz-text-secondary)' }}>
    {t('probe.observations')} · {features.map(f => t('adminExt.cap_' + f)).join(' / ')}
  </div>;
}

export function VerifiedEfforts({ levels, features }: { levels?: Record<string, string[]>; features?: string[] }) {
  const { t } = useTranslation('common');
  const values = Object.entries(levels ?? {}).map(([p, ls]) => protocolNames[p] + ' · ' + ls.join(' / '));
  if (features?.length) values.push('Responses · ' + features.map(f => t('adminExt.cap_' + f)).join(' / '));
  if (!values.length) return null;
  return <div style={{ color: 'var(--ant-color-success, #389e0d)', fontSize: 12, overflowWrap: 'anywhere' }}>
    ✓ {t('effortCheck.recent')} · {values.join(' · ')}
  </div>;
}
