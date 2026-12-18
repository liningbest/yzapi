import { Checkbox, Typography } from 'antd';
import { useTranslation } from 'react-i18next';

export const featureOptions = [
  'websocket', 'compact', 'audio', 'video', 'server_video',
  'storage', 'files', 'cache', 'background', 'codex_persistent',
];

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
  mode?: string;
  inherited?: string[];
  value?: string[];
}

export function resolveFeatures({ mode, inherited, value }: FeatureSettings) {
  const override = Boolean(value?.length);
  const preset = inherited?.length ? inherited : defaults(mode);
  const patch = override && inheritsFeatures(value);
  const base = [...new Set(preset.filter(f => f !== 'basic').map(f => f === 'cpa_video' ? 'server_video' : f))];
  const selected = patch ? featureOptions.filter(f =>
    value!.includes('+' + f) || (base.includes(f) && !value!.includes('-' + f))
  ) : [...new Set((override ? value! : preset)
    .filter(f => f !== 'basic')
    .map(f => f === 'cpa_video' ? 'server_video' : f))];
  return { override, patch, base, selected };
}

interface Props extends FeatureSettings {
  onChange?: (features: string[]) => void;
}

export default function MappingFeatures({ mode, inherited, value, onChange }: Props) {
  const { t } = useTranslation('common');
  const { override, patch, base, selected } = resolveFeatures({ mode, inherited, value });
  const label = (f: string) => t(`adminExt.cap_${f}`);
  const summary = selected.length ? selected.map(label).join(' · ') : t('adminExt.basicOnly');
  const source = patch ? t('capCheck.partial') : override ? t('adminExt.mappingCustom') : inherited?.length ? t('adminExt.oldDefault') : t('adminExt.modeDefault');
  return (
    <details style={{ fontSize: 12, lineHeight: 1.65, overflowWrap: 'anywhere' }}>
      <summary style={{ cursor: 'pointer', color: override ? 'var(--yz-text)' : 'var(--yz-text-secondary)' }}>
        {t('adminExt.features')} · {source}{override && ' · ' + summary}
      </summary>
      <div style={{ padding: '6px 0', display: 'grid', gap: 6 }}>
        {onChange && <Checkbox checked={override} onChange={e => onChange(e.target.checked ? ['basic', ...selected] : [])}>
          {t('adminExt.overrideMapping')}
        </Checkbox>}
        {override && onChange ? <>
          <Checkbox.Group value={selected} style={{ display: 'flex', gap: '4px 10px' }}
            options={featureOptions.map(f => ({ value: f, label: label(f) }))}
            onChange={next => onChange(patch
              ? featureOptions.filter(f => next.includes(f) !== base.includes(f)).map(f => (next.includes(f) ? '+' : '-') + f)
              : ['basic', ...next])} />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t(patch ? 'capCheck.patchHint' : 'adminExt.featureHint')}</Typography.Text>
        </> : !override && <span>{summary}</span>}
        {((override && onChange) || selected.includes('server_video')) && <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('adminExt.serverVideoHint')}</Typography.Text>}
      </div>
    </details>
  );
}
