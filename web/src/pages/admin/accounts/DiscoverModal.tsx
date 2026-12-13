import { useEffect, useMemo, useState } from 'react';
import { Alert, Button, Checkbox, Input, Modal, Space, Typography } from 'antd';
import { useTranslation } from 'react-i18next';
import { EmptyState, NeutralTag, type NeutralTone } from '@/components';
import type { ActivationStatus } from '@/types';

export interface MissingMapping {
  request_model: string;
  upstream_model: string;
  reason: 'missing' | 'not_found';
}

interface Props {
  open: boolean;
  /** Model names returned by the upstream. */
  models: string[];
  /** Activation per model, for presets whose discovery probes it (Volcengine Ark tasks). */
  status?: Record<string, ActivationStatus>;
  /** Names that already exist in the mappings (pre-checked and locked). */
  mapped: string[];
  /** Currently configured mappings whose upstream model is absent from the fetched list (or probed not_found). */
  missing?: MissingMapping[];
  onRemoveMissing?: (upstreamModels: string[]) => void;
  onCancel: () => void;
  onConfirm: (names: string[]) => void;
}

/** Searchable checkbox list of discovered models. */
const STATUS_TONE: Record<ActivationStatus, NeutralTone> = {
  open: 'success',
  not_open: 'warning',
  not_found: 'danger',
  unknown: 'neutral',
};
const STATUS_RANK: Record<ActivationStatus, number> = { open: 0, unknown: 1, not_open: 2, not_found: 3 };

export default function DiscoverModal({ open, models: rawModels, status, mapped, missing, onRemoveMissing, onCancel, onConfirm }: Props) {
  const { t } = useTranslation(['accounts', 'common']);
  const [q, setQ] = useState('');
  const [selected, setSelected] = useState<string[]>([]);

  useEffect(() => {
    if (open) {
      setQ('');
      setSelected([]);
    }
  }, [open]);

  const mappedSet = useMemo(() => new Set(mapped), [mapped]);
  // With activation known, activated models come first (stable within a state).
  const models = useMemo(
    () =>
      status
        ? [...rawModels].sort((a, b) => STATUS_RANK[status[a] ?? 'unknown'] - STATUS_RANK[status[b] ?? 'unknown'])
        : rawModels,
    [rawModels, status],
  );
  const filtered = useMemo(() => {
    const kw = q.trim().toLowerCase();
    return kw ? models.filter((m) => m.toLowerCase().includes(kw)) : models;
  }, [models, q]);
  // "Select all" leaves out models the upstream says are not activated or not usable.
  const unmapped = useMemo(
    () => models.filter((m) => !mappedSet.has(m) && !(status && (status[m] === 'not_open' || status[m] === 'not_found'))),
    [models, mappedSet, status],
  );

  const toggle = (name: string, checked: boolean) => {
    setSelected((prev) => (checked ? Array.from(new Set([...prev, name])) : prev.filter((x) => x !== name)));
  };

  return (
    <Modal
      open={open}
      title={t('accounts:discover.title')}
      onCancel={onCancel}
      width={520}
      destroyOnClose
      footer={
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
          <Space size={4}>
            <Typography.Text type="secondary">{t('accounts:discover.selected', { count: selected.length })}</Typography.Text>
            <Button type="link" size="small" disabled={!unmapped.length} onClick={() => setSelected(unmapped)}>
              {t('accounts:discover.selectAll')}
            </Button>
            <Button type="link" size="small" disabled={!selected.length} onClick={() => setSelected([])}>
              {t('accounts:discover.clear')}
            </Button>
          </Space>
          <Space>
            <Button onClick={onCancel}>{t('common:action.cancel')}</Button>
            <Button type="primary" disabled={!selected.length} onClick={() => onConfirm(selected)}>
              {t('accounts:discover.confirm')}
            </Button>
          </Space>
        </div>
      }
    >
      <Typography.Paragraph type="secondary" style={{ fontSize: 12, marginBottom: 12 }}>
        {t('accounts:discover.hint')}
        {status ? ' ' + t('accounts:discover.activationHint') : ''}
      </Typography.Paragraph>
      {missing && missing.length > 0 ? (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 12 }}
          message={t('accounts:discover.missingTitle', { count: missing.length })}
          description={
            <div>
              <div style={{ fontSize: 12, marginBottom: 6 }}>{t('accounts:discover.missingDesc')}</div>
              <div
                style={{
                  maxHeight: 110,
                  overflow: 'auto',
                  display: 'flex',
                  flexDirection: 'column',
                  gap: 4,
                  marginBottom: onRemoveMissing ? 8 : 0,
                }}
              >
                {missing.map((m, i) => (
                  <div
                    key={`${m.request_model}=>${m.upstream_model}#${i}`}
                    style={{ display: 'flex', alignItems: 'center', gap: 6, fontSize: 12 }}
                  >
                    <span className="yz-mono" style={{ wordBreak: 'break-all' }}>
                      {m.request_model && m.request_model !== m.upstream_model
                        ? `${m.request_model} -> ${m.upstream_model}`
                        : m.upstream_model}
                    </span>
                    <NeutralTag tone={m.reason === 'not_found' ? 'danger' : 'warning'}>
                      {t(m.reason === 'not_found' ? 'accounts:discover.activation.not_found' : 'accounts:discover.missingTag')}
                    </NeutralTag>
                  </div>
                ))}
              </div>
              {onRemoveMissing ? (
                <Button size="small" danger onClick={() => onRemoveMissing(missing.map((m) => m.upstream_model))}>
                  {t('accounts:discover.removeMissing')}
                </Button>
              ) : null}
            </div>
          }
        />
      ) : null}
      <Input.Search
        allowClear
        value={q}
        onChange={(e) => setQ(e.target.value)}
        placeholder={t('accounts:discover.searchPlaceholder')}
        style={{ marginBottom: 12 }}
      />
      {models.length === 0 ? (
        <EmptyState title={t('accounts:discover.empty')} />
      ) : filtered.length === 0 ? (
        <EmptyState title={t('accounts:discover.noMatch')} />
      ) : (
        <div
          style={{
            maxHeight: 380,
            overflow: 'auto',
            border: '1px solid var(--yz-border)',
            borderRadius: 6,
            padding: '4px 0',
          }}
        >
          {filtered.map((name) => {
            const locked = mappedSet.has(name);
            const checked = locked || selected.includes(name);
            return (
              <label
                key={name}
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 10,
                  padding: '7px 12px',
                  cursor: locked ? 'default' : 'pointer',
                }}
              >
                <Checkbox checked={checked} disabled={locked} onChange={(e) => toggle(name, e.target.checked)} />
                <span className="yz-mono" style={{ flex: 1, fontSize: 13, wordBreak: 'break-all' }}>
                  {name}
                </span>
                {status?.[name] ? (
                  <NeutralTag tone={STATUS_TONE[status[name]]}>{t(`accounts:discover.activation.${status[name]}`)}</NeutralTag>
                ) : null}
                {locked ? <NeutralTag>{t('accounts:discover.mapped')}</NeutralTag> : null}
              </label>
            );
          })}
        </div>
      )}
    </Modal>
  );
}
