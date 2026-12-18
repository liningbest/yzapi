import { Checkbox, Typography } from 'antd';
import { useTranslation } from 'react-i18next';
import type { ReasoningInfo } from '@/types';

const levels = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];

interface Props {
  value?: string[];
  onChange?: (levels: string[]) => void;
  discovered?: ReasoningInfo;
  responses: boolean;
}

export default function MappingReasoning({ value, onChange, discovered, responses }: Props) {
  const { t } = useTranslation('common');
  const manual = !!value?.length;
  const fixed = levels.filter(v => (manual ? value : discovered?.levels)?.includes(v));
  const ultra = manual ? value?.includes('ultra') : !!discovered?.ultra_effort;
  const summary = [...fixed, ...(ultra ? ['Ultra'] : [])].join(' · ');
  return (
    <details style={{ fontSize: 12, lineHeight: 1.7, overflowWrap: 'anywhere' }}>
      <summary style={{ cursor: 'pointer', color: manual ? 'var(--yz-text)' : 'var(--yz-text-secondary)' }}>
        {t('portal.effort')} · {t(manual ? 'reason.manual' : 'reason.auto')} · {summary || t(manual ? 'reason.off' : 'reason.unknown')}
      </summary>
      <div style={{ display: 'grid', gap: 6, padding: '6px 0' }}>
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
        {discovered?.persistent && responses && <span>{t('reason.reported')}</span>}
        <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('reason.hint')}</Typography.Text>
        {responses && <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('reason.persistent')}</Typography.Text>}
      </div>
    </details>
  );
}
