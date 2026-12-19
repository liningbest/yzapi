import { Evidence, ProbeHistory } from './ProbeDetails';
import { useEffect, useRef, useState } from 'react';
import { Alert, Button, Checkbox, Modal, Select, Space, Tag, Typography } from 'antd';
import { useTranslation } from 'react-i18next';
import { useQueryClient } from '@tanstack/react-query';
import { accountsApi, type ProbeResult } from '@/api';
import { protocolNames } from '@/components/ModelCatalog';
import type { Account, ModelMapping } from '@/types';

const fixed = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
const options = (proto: string) => proto === 'anthropic-messages' ? fixed.slice(2)
  : proto === 'gemini-generate' ? fixed.slice(1, 5) : fixed;

export default function EffortDialog({ account, mapping, onClose }: {
  account: Account; mapping: ModelMapping; onClose: () => void;
}) {
  const { t } = useTranslation('common');
  const qc = useQueryClient();
  const protocols = account.protocols.filter(p => protocolNames[p]);
  const [proto, setProto] = useState(protocols[0]);
  const [levels, setLevels] = useState(['medium']);
  const [running, setRunning] = useState(false);
  const [error, setError] = useState(false);
  const [results, setResults] = useState<(ProbeResult & { key: number; level: string })[]>([]);
  const cancel = useRef<AbortController>();
  useEffect(() => () => cancel.current?.abort(), []);
  const count = Math.max(1, account.key_count ?? 1);
  const run = async () => {
    if (cancel.current || !mapping.id) return;
    const ctrl = new AbortController();
    cancel.current = ctrl;
    setRunning(true);
    setError(false);
    setResults([]);
    let revision = '';
    try {
      for (const level of levels) {
        for (let key = 0; key < count; key++) {
          if (ctrl.signal.aborted) return;
          const r = await accountsApi.checkEffort(account.id, mapping.id, proto, level, key, revision, ctrl.signal);
          if (r.key_count !== count || (revision && r.revision !== revision)) throw new Error();
          revision = r.revision;
          setResults(prev => [...prev, { key, level, ...r.result }]);
          if ([401, 403, 429].includes(r.result.http ?? 0)) return;
        }
      }
    } catch {
      if (!ctrl.signal.aborted) setError(true);
    } finally {
      cancel.current = undefined;
      setRunning(false);
      for (const queryKey of [['admin', 'accounts'], ['admin', 'account', account.id], ['user', 'models']]) {
        void qc.invalidateQueries({ queryKey });
      }
    }
  };
  return <Modal open centered styles={{ body: { maxHeight: '65vh', overflowY: 'auto', overflowWrap: 'anywhere' } }} title={t('effortCheck.title')} onCancel={() => { cancel.current?.abort(); onClose(); }}
    footer={<Space wrap>
      <Button onClick={() => { cancel.current?.abort(); onClose(); }}>{t(running ? 'playground.stop' : 'action.close')}</Button>
      <Button type="primary" loading={running} disabled={!levels.length} onClick={run}>{t('effortCheck.run')}</Button>
    </Space>}>
    <Space direction="vertical" size={12} style={{ width: '100%' }}>
      <Typography.Text strong>{account.name} · {mapping.request_model} → {mapping.upstream_model}</Typography.Text>
      <Alert type="warning" showIcon message={t('effortCheck.cost', { count, total: levels.length * count * 2 })} />
      <Select disabled={running} style={{ width: '100%' }} value={proto}
        options={protocols.map(value => ({ value, label: protocolNames[value] }))}
        onChange={value => { setProto(value); setLevels(['medium']); setResults([]); setError(false); }} />
      <Checkbox.Group disabled={running} options={options(proto)} value={levels}
        onChange={values => { setLevels(values); setResults([]); }} />
      <Typography.Text type="secondary">{t('effortCheck.hint')}</Typography.Text>
      {results.map(r => <div key={r.level + r.key}>
        <Tag color={r.reason === 'verified' ? 'green' : r.reason === 'rejected' ? 'red' : 'orange'}>{r.level} · Key {r.key + 1}</Tag>
        {t('effortCheck.' + r.reason)}{r.http ? ' · HTTP ' + r.http : ''}
        <Evidence result={r} />
      </div>)}
      {mapping.id && <ProbeHistory account={account.id} mapping={mapping.id} running={running} />}
      {error && <Alert type="error" message={t('effortCheck.error')} />}
    </Space>
  </Modal>;
}
