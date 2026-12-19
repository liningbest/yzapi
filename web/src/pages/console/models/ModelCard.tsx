import { NativeCatalog, Observations, VerifiedEfforts } from '@/components/ModelCatalog';
import { Card, Space, Tag, Tooltip, Typography } from 'antd';
import { ApiOutlined, AppstoreOutlined, ThunderboltOutlined } from '@ant-design/icons';
import { useTranslation } from 'react-i18next';
import { KindTag, ProviderAvatar, TypeTag } from '@/components';
import type { UserModel } from '@/types';

import { Link } from 'react-router-dom';
import { hasCodexPersistent } from './reasoning';
import { money } from '../BalanceControls';

const protocols: Record<string, string> = {
  'openai-completions': 'Chat', 'openai-responses': 'Responses', 'anthropic-messages': 'Messages',
  'gemini-generate': 'Gemini', 'openai-images': 'Images', 'openai-embeddings': 'Embeddings', 'custom-json': 'JSON',
};

interface Props {
  model: UserModel;
}

const AVATAR_SIZE = 28;

function GatewayAvatar({ kind }: { kind: 'virtual' | 'group' }) {
  const virtual = kind === 'virtual';
  return (
    <span
      style={{
        display: 'inline-flex',
        alignItems: 'center',
        justifyContent: 'center',
        width: AVATAR_SIZE,
        height: AVATAR_SIZE,
        borderRadius: 4,
        border: '1px solid var(--yz-border)',
        background: 'var(--yz-track)',
        color: 'var(--yz-text-secondary)',
        fontSize: 14,
        flexShrink: 0,
      }}
    >
      {virtual ? <ThunderboltOutlined /> : <AppstoreOutlined />}
    </span>
  );
}

export default function ModelCard({ model }: Props) {
  const { t } = useTranslation(['console', 'common']);
  const isGateway = model.kind === 'virtual' || model.kind === 'group';
  const groupModels = model.models ?? [];

  const { rates, profiles = [] } = model;
  const query = '?model=' + encodeURIComponent(model.name);
  const preferResponses = profiles.some(p => !p.chat_only && p.automatic?.length);
  const canChat = !model.protocols || model.protocols.includes('openai-completions');
  const responses = model.protocols?.includes('openai-responses');
  const native = model.native_profiles?.[0]?.protocol ?? (!canChat && !responses
    ? model.protocols?.find(p => p === 'anthropic-messages' || p === 'gemini-generate') : undefined);
  const tab = model.type === 'custom' ? 'custom' : model.type === 'image' ? 'images' : model.type === 'embedding' ? 'embedding' :
    native === 'anthropic-messages' ? 'claude-code' : native === 'gemini-generate' ? 'gemini-cli' :
    responses ? 'responses' : canChat ? 'sdk' : model.protocols?.includes('gemini-generate') ? 'gemini-cli' : 'claude-code';
  return (
    <Card hoverable className="yz-card" styles={{ body: { padding: 14 } }}>
      <div style={{ display: 'flex', gap: 10, alignItems: 'flex-start' }}>
        {model.kind === 'virtual' || model.kind === 'group' ? (
          <GatewayAvatar kind={model.kind} />
        ) : !model.provider ? <ApiOutlined style={{ fontSize: 22 }} /> : (
          <ProviderAvatar provider={model.provider} size={AVATAR_SIZE} />
        )}
        <div style={{ flex: 1, minWidth: 0 }}>
          <Typography.Text
            strong
            className="yz-mono"
            ellipsis={{ tooltip: model.name }}
            copyable={{ text: model.name, tooltips: [t('console:models.copyName'), t('common:action.copied')] }}
            style={{ maxWidth: '100%', fontSize: 13 }}
          >
            {model.name}
          </Typography.Text>
          <Typography.Text type="secondary" style={{ display: 'block', fontSize: 12, marginTop: 2 }}>
            {isGateway ? t('console:models.gateway') : model.provider}
          </Typography.Text>
        </div>
      </div>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, marginTop: 12 }}>
        <TypeTag type={model.type} />
        {model.kind === 'virtual' ? <KindTag kind="virtual" /> : null}
        {model.kind === 'group' ? (
          <Tooltip
            title={
              groupModels.length ? (
                <div>
                  <div style={{ fontWeight: 600, marginBottom: 4 }}>{t('console:models.groupOrder')}</div>
                  <div className="yz-mono" style={{ wordBreak: 'break-all' }}>
                    {groupModels.join(' → ')}
                  </div>
                </div>
              ) : undefined
            }
          >
            <span style={{ display: 'inline-flex' }}>
              <KindTag kind="group" />
            </span>
          </Tooltip>
        ) : null}
      </div>
      <Space wrap size={[4, 4]} style={{ marginTop: 10 }}>
        {model.protocols?.map(p => <Tag key={p} style={{ margin: 0 }}>{protocols[p] || p}</Tag>)}
      </Space>
      <div style={{ fontSize: 12, margin: '12px 0' }}>
        {rates ? <>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('common:portal.unit')} · {rates.currency}</Typography.Text>
          {['input', 'output', 'cached'].map((label, i) => <div key={label} style={{ display: 'flex', justifyContent: 'space-between', gap: 8 }}>
            <span>{t('common:portal.' + label)}</span>
            <span style={{ fontVariantNumeric: 'tabular-nums' }}>{money(rates.low[i], rates.currency, 'rate')}
              {rates.high[i] !== rates.low[i] && ' – ' + money(rates.high[i], rates.currency, 'rate')}</span>
          </div>)}
        </> : <Typography.Text type="secondary">{t('common:portal.noRate')}</Typography.Text>}
      </div>
      <VerifiedEfforts levels={model.verified_efforts} />
      {model.protocol_declarations?.map(p => <NativeCatalog key={p.protocol} info={p} />)}
      {model.native_profiles?.map(p => <NativeCatalog key={p.protocol} info={p} />)}
      {profiles.map((p, i) => <div key={i} style={{ borderTop: '1px solid var(--yz-border)', padding: '8px 0', fontSize: 12 }}>
        <div style={{ marginBottom: 5 }}>{p.chat_only ? 'Chat' : p.chat ? 'Chat / Responses' : 'Responses'} {profiles.length > 1 && ' · ' + (i + 1)}
          {p.context && ' · ' + t('common:portal.context', { n: p.context.toLocaleString() })}</div>
        {(!!p.levels?.length || p.ultra_effort || hasCodexPersistent(p)) && (
          <Space size={[4, 4]} wrap style={{ display: 'flex', marginBottom: 5 }}>
            <span style={{ color: 'var(--yz-text-secondary)' }}>{t('common:portal.effort')} {p.levels?.length ? '· ' + (p.mixed_levels ? t('common:reason.manual') + ' / ' + t('common:effortCheck.declared') : t(p.manual_levels ? 'common:reason.manual' : 'common:effortCheck.declared')) : ''}</span>
            {p.levels?.map(level => <Tag key={level} style={{ margin: 0 }}>{level}</Tag>)}
            {p.ultra_effort && <Tag color="purple" style={{ margin: 0 }}>Ultra · {p.ultra_effort}</Tag>}
            {hasCodexPersistent(p) && (
              <Tag color={p.verified.includes('codex_persistent') ? 'green' : 'blue'} style={{ margin: 0, whiteSpace: 'normal' }}>
                {p.verified.includes('codex_persistent') && '✓ '}Codex Persistent{p.automatic?.includes('codex_persistent') ? ' · ' + t('common:reason.auto') : p.manual_features?.includes('codex_persistent') && ' · ' + t('common:reason.manual')}{p.chat && ' · Responses'}
              </Tag>
            )}
          </Space>
        )}
        <Observations features={p.observed} />
        <Space size={[4, 4]} wrap>
          {p.paused?.map(f => <Tag key={f} color="orange" style={{ maxWidth: '100%', overflowWrap: 'anywhere', whiteSpace: 'normal' }}>{t('common:probe.paused')} · {t('common:adminExt.cap_' + f)}</Tag>)}
          {p.features.filter(f => f !== 'codex_persistent').map(f => <Tag key={f} color={p.verified.includes(f) ? 'green' : 'blue'} style={{ margin: 0, whiteSpace: 'normal' }}>
            {p.verified.includes(f) && '✓ '}{t('common:adminExt.cap_' + f)}{p.automatic?.includes(f) ? ' · ' + t('common:reason.auto') : p.manual_features?.includes(f) && ' · ' + t('common:reason.manual')}
          </Tag>)}
          {model.persistent && p.features.includes('background') && <Tag color="blue">{t('common:portal.persistent')}</Tag>}
        </Space>
      </div>)}
      <Space style={{ marginTop: 10 }} size={18}>
        {model.type === 'text' && (canChat || responses || native) && <Link to={'/console/playground' + query + (native ? '&protocol=' + native : preferResponses ? '&protocol=responses' : '')}>{t('common:nav.playground')}</Link>}
        <Link to={'/console/guide' + query + '&tab=' + tab}>{t('common:nav.guide')}</Link>
      </Space>
    </Card>
  );
}
