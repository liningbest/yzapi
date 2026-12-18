import { useTranslation } from 'react-i18next';
import type { CallLog } from '@/types';

export default function ForwardedEffort({ log }: { log: Pick<CallLog, 'requested_effort' | 'effective_effort'> }) {
  const { t } = useTranslation('common');
  const translated = log.requested_effort === 'persistent' && log.effective_effort === 'disabled';
  return <>{log.effective_effort}{translated && <div style={{ fontSize: 12, color: 'var(--yz-text-secondary)' }}>
    {t('reason.persistentWire')}
  </div>}</>;
}
