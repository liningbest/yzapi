import { Checkbox, Space, Tag, Typography } from 'antd';
import { useTranslation } from 'react-i18next';
import { CatalogState, Declarations, protocolNames } from '@/components/ModelCatalog';
import type { CatalogStatus, ReasoningInfo } from '@/types';
import { resolveFeatures, type FeatureSettings } from './MappingFeatures';

const levels = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];

interface Props {
  status?: CatalogStatus;
  value?: string[];
  onChange?: (levels: string[]) => void;
  discovered?: ReasoningInfo;
  responses?: FeatureSettings;
}

export default function MappingReasoning({ value, onChange, discovered, responses, status }: Props) {
  const { t } = useTranslation('common');
  const manual = !!value?.length;
  const fixed = levels.filter(v => (manual ? value : discovered?.levels)?.includes(v));
  const ultra = manual ? value?.includes('ultra') : !!discovered?.ultra_effort;
  const summary = [...fixed, ...(ultra ? ['Ultra'] : [])].join(' · ');
  const perProtocol = Object.values(discovered?.declarations ?? {}).filter(d => d.levels?.length)
    .map(d => protocolNames[d.protocol] + ' · ' + d.levels!.join(' / ')).join(' · ');
  const scoped = !manual && Object.values(discovered?.declarations ?? {}).some(d => d.scoped);
  const display = !manual && discovered?.pool_levels ? t('catalog.' + discovered.pool_levels) : scoped ? perProtocol || t('catalog.noLevels') : summary || (manual ? t('reason.off') : perProtocol ? perProtocol :
    !status ? t('reason.unknown') : discovered ? t('catalog.noLevels') : '');
  const reported = !!discovered?.persistent;
  const expired = status?.state === 'expired';
  const state = responses && resolveFeatures({ ...responses, discovered: expired ? undefined : discovered });
  const paused = responses?.paused?.includes('codex_persistent') && state?.automatic.includes('codex_persistent');
  const enabled = state?.selected.includes('codex_persistent');
  const automatic = state?.automatic.includes('codex_persistent');
  // A preset alone permits forwarding but does not advertise Persistent in the catalog.
  const presetOnly = enabled && !reported && !responses?.inherited?.length &&
    !responses?.value?.some(f => f === 'codex_persistent' || f === '+codex_persistent');
  return (
    <details style={{ fontSize: 12, lineHeight: 1.7, overflowWrap: 'anywhere' }}>
      <summary style={{ cursor: 'pointer', color: manual ? 'var(--yz-text)' : 'var(--yz-text-secondary)' }}>
        {t('portal.effort')} · {t(manual ? 'reason.manual' : 'reason.auto')}{display && ' · ' + display}
        {responses && (reported || enabled) && <>
          {' · Persistent'}
          {paused && ' · ' + t('probe.paused')}
          {!paused && automatic && ` (${t('reason.automatic')})`}
          {!enabled && ` (${t('reason.mappingOff')})`}
          {!reported && ` (${t('reason.unreported')})`}
        </>}
        <CatalogState status={status} declared={!!discovered} unreported={!!enabled && !reported} />
      </summary>
      <div style={{ display: 'grid', gap: 6, padding: '6px 0' }}>
        <Declarations entry={discovered} />
        {manual && !!discovered?.levels?.length && <span>{t('reason.reported')} · {discovered.levels.join(' / ')}</span>}
        {onChange && <Checkbox checked={manual} onChange={e => onChange(e.target.checked
          ? fixed.length ? [...fixed, ...(ultra ? ['ultra'] : [])] : ['off'] : [])}>
          {t('reason.override')}
        </Checkbox>}
        {onChange && manual && <>
          <Checkbox.Group options={levels} value={fixed} style={{ display: 'flex', flexWrap: 'wrap', gap: 6 }}
            onChange={next => onChange(next.length ? [...next, ...(ultra ? ['ultra'] : [])] : ['off'])} />
          <Checkbox disabled={!fixed.length} checked={ultra}
            onChange={e => onChange(e.target.checked ? [...fixed, 'ultra'] : fixed)}>Ultra</Checkbox>
        </>}
        <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('reason.hint')}</Typography.Text>
        {responses && <>
          <Space wrap size={[6, 4]}>
            <strong>Codex Persistent</strong>
            {reported
              ? <Tag style={{ margin: 0 }} color={expired ? 'orange' : 'blue'}>{t(expired ? 'catalog.expired' : 'reason.reported')}</Tag>
              : <Tag style={{ margin: 0 }}>{t('reason.unreported')}</Tag>}
            <Tag style={{ margin: 0 }} color={paused ? 'orange' : enabled ? 'green' : undefined}>{t(paused ? 'probe.paused' : automatic ? 'reason.automatic' : enabled ? 'reason.mappingOn' : 'reason.mappingOff')}</Tag>
          </Space>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            {presetOnly && t('reason.presetOnly') + ' '}{t('reason.persistent')}
          </Typography.Text>
        </>}
      </div>
    </details>
  );
}
