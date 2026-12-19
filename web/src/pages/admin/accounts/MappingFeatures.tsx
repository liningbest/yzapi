import type { ReasoningInfo } from '@/types';
import { Checkbox, Tag, Typography } from 'antd';
import { useTranslation } from 'react-i18next';

export const featureOptions = [
  'websocket', 'compact', 'audio', 'video', 'server_video',
  'storage', 'files', 'cache', 'background', 'codex_persistent',
];

const mappingOptions = [...featureOptions, 'local_history', 'local_frames'];

// These presets mirror defaultResponseFeature. New options stay opt-in.
function defaults(mode?: string) {
  if (mode === 'custom') return [];
  if (mode === 'magpie' || mode === 'cpa') return ['websocket', 'compact', 'audio', 'codex_persistent'];
  const http = ['compact', 'audio', 'video', 'storage', 'files', 'cache', 'background'];
  return mode === 'openai' ? ['websocket', ...http] : http;
}

export function inheritsFeatures(value?: string[]) {
  return !value?.length || /^[+-]/.test(value[0]);
}

export interface FeatureSettings {
  paused?: string[];
  discovered?: ReasoningInfo;
  mode?: string;
  inherited?: string[];
  value?: string[];
}

// Same precedence as gateway.ResolveResponseFeature. The saved value only
// contains operator choices. Catalog refreshes never become form edits.
export function resolveFeatures({ mode, inherited, value, discovered }: FeatureSettings) {
  const full = !inheritsFeatures(value);
  const account = mode && mode !== 'legacy' && inherited?.length ? inherited : undefined;
  const preset = account ?? defaults(mode);
  const declared = featureOptions.filter(f => f === 'codex_persistent'
    ? discovered?.persistent : discovered?.responses_features?.includes(f));
  const automatic = account || full ? [] : declared.filter(f =>
    !value?.includes('+' + f) && !value?.includes('-' + f));
  const selected = mappingOptions.filter(f => {
    if (full) return value?.includes(f) || (f === 'server_video' && value?.includes('cpa_video'));
    if (value?.includes('-' + f)) return false;
    return value?.includes('+' + f) || automatic.includes(f) || preset.includes(f);
  });
  return { full, declared, automatic, selected, preset };
}

interface Props extends FeatureSettings {
  decoder?: boolean;
  expired?: boolean;
  onChange?: (features: string[]) => void;
}

export default function MappingFeatures({ paused, decoder, onChange, expired, discovered, ...rest }: Props) {
  const { t } = useTranslation('common');
  const { value, mode, inherited } = rest;
  const legacy = !mode || mode === 'legacy';
  const { full, declared, automatic, selected, preset } = resolveFeatures({ ...rest, discovered: expired ? undefined : discovered });
  const reported = expired ? resolveFeatures({ discovered }).declared : declared;
  const label = (f: string) => t(`adminExt.cap_${f}`);
  const summary = selected.length ? selected.map(label).join(' · ') : t('adminExt.basicOnly');
  const source = full ? 'adminExt.mappingCustom' : value?.length ? 'capCheck.partial'
    : inherited?.length ? 'adminExt.oldDefault' : 'adminExt.modeDefault';
  const change = (feature: string, sign: string) => {
    const next = (value ?? []).filter(f => f.slice(1) !== feature);
    if (sign) next.push(sign + feature);
    onChange?.(next);
  };
  return (
    <details style={{ fontSize: 12, lineHeight: 1.65, overflowWrap: 'anywhere' }}>
      <summary style={{ overflowWrap: 'anywhere', cursor: 'pointer', color: value?.length ? 'var(--yz-text)' : 'var(--yz-text-secondary)' }}>
        {t('adminExt.features')} · {t(source)}
        {automatic.some(f => !paused?.includes(f)) && ' · ' + t('reason.automatic') + ' ' + automatic.filter(f => !paused?.includes(f)).map(label).join(' / ')}
        {!!paused?.length && <Tag style={{ whiteSpace: 'normal', overflowWrap: 'anywhere', maxWidth: '100%' }} color="orange">{t('probe.paused')} · {paused.map(label).join(' / ')}</Tag>}
        {!full && selected.filter(f => f.startsWith('local_')).map(f => <Tag key={f} style={{ whiteSpace: 'normal', overflowWrap: 'anywhere', maxWidth: '100%' }}>{label(f)}</Tag>)}
        {full && ' · ' + summary}
      </summary>
      <div style={{ padding: '6px 0', display: 'grid', gap: 6 }}>
        {onChange && <Checkbox checked={full} onChange={e => onChange(e.target.checked ? ['basic', ...selected] : [])}>
          {t('adminExt.overrideMapping')} · {t('reason.freeze')}
        </Checkbox>}
        {full && onChange ? <>
          <Checkbox.Group value={selected} style={{ display: 'flex', gap: '4px 10px' }}
            options={mappingOptions.map(f => ({ value: f, label: label(f) }))}
            onChange={next => onChange(['basic', ...next])} />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('reason.full')}</Typography.Text>
        </> : !full && onChange ? <>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('reason.autoHint')}</Typography.Text>
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(min(100%, 268px), 1fr))', gap: '6px 18px' }}>
            {mappingOptions.map(f => {
              const sign = value?.includes('+' + f) ? '+' : value?.includes('-' + f) ? '-' : '';
              const fallback = (legacy || !inherited?.length) && declared.includes(f) ? t('reason.automatic')
                : t('reason.auto') + ' · ' + t(!preset.includes(f) ? 'reason.defaultOff' :
                  legacy || (f === 'codex_persistent' && !inherited?.length) ? 'reason.passthrough' : 'reason.defaultOn');
              return <label key={f} style={{ display: 'flex', alignItems: 'center', flexWrap: 'wrap', gap: 4 }}>
                <span style={{ flex: '1 1 105px' }}>{label(f)}</span>
                <select aria-label={label(f)} value={sign} onChange={e => change(f, e.target.value)}
                  style={{ maxWidth: '100%', padding: '4px 6px', fontSize: 12, color: 'var(--yz-text)', background: 'var(--yz-bg)', borderRadius: 5, border: '1px solid var(--yz-border)' }}>
                  <option value="">{fallback}</option>
                  <option value="+">{t('reason.forceOn')}</option>
                  <option value="-">{t('reason.forceOff')}</option>
                </select>
              </label>;
            })}
          </div>
        </> : <span>{summary}</span>}
        {!!reported.length && <div><Tag color={expired ? 'orange' : 'blue'}>{t(expired ? 'catalog.expired' : 'reason.reported')}</Tag>{reported.map(label).join(' · ')}</div>}
        {onChange && <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('probe.optIn')}</Typography.Text>}
        {decoder === false && selected.includes('local_frames') && <Tag color="orange" style={{ whiteSpace: 'normal', overflowWrap: 'anywhere', maxWidth: '100%' }}>{t('probe.decoder')}</Tag>}
        {(onChange || selected.includes('server_video')) && <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('adminExt.serverVideoHint')}</Typography.Text>}
      </div>
    </details>
  );
}
