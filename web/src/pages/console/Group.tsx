import { Alert, Card, Col, List, Progress, Row, Skeleton, Tooltip, Typography } from 'antd';
import { AppstoreOutlined, DashboardOutlined, KeyOutlined, PieChartOutlined, WalletOutlined } from '@ant-design/icons';
import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { userApi } from '@/api';
import { NeutralTag, PageHeader, StatCard, StatGroup, TokenText } from '@/components';
import type { MyGroup } from '@/types';
import { PRIMARY, SEMANTIC } from '@/utils/constants';
import { formatMoney, formatNumber, formatTokens } from '@/utils/format';

const MAX_VISIBLE_MODELS = 6;

function ModelTags({ models }: { models: string[] }) {
  const { t } = useTranslation(['console', 'common']);
  const visible = models.slice(0, MAX_VISIBLE_MODELS);
  const rest = models.slice(MAX_VISIBLE_MODELS);
  return (
    <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6 }}>
      {visible.map((m, i) => (
        <NeutralTag key={`${i}-${m}`} mono>
          <span style={{ color: 'var(--yz-text-tertiary)', marginRight: 4 }}>{i + 1}</span>
          {m}
        </NeutralTag>
      ))}
      {rest.length ? (
        <Tooltip title={<div className="yz-mono" style={{ wordBreak: 'break-all' }}>{rest.join(' → ')}</div>}>
          <NeutralTag style={{ cursor: 'default' }}>+{rest.length}</NeutralTag>
        </Tooltip>
      ) : null}
      {models.length === 0 ? <Typography.Text type="secondary">{t('common:common.none')}</Typography.Text> : null}
    </div>
  );
}

function Meter({ used, quota, money, currency }: { used: number; quota: number; money?: boolean; currency?: string }) {
  const { t } = useTranslation(['console', 'common']);
  const ratio = quota > 0 ? used / quota : 0;
  const percent = Math.min(100, ratio * 100);
  const exceeded = quota > 0 && ratio >= 1;
  const strokeColor = exceeded ? SEMANTIC.danger : ratio >= 0.8 ? SEMANTIC.warning : PRIMARY;
  const fmt = (v: number) => (money ? formatMoney(v, currency) : formatNumber(v));

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8 }}>
        {money ? (
          <span style={{ fontSize: 22, fontWeight: 600, letterSpacing: -0.3, lineHeight: 1.2, fontVariantNumeric: 'tabular-nums' }}>
            {formatMoney(used, currency)}
          </span>
        ) : (
          <TokenText value={used} style={{ fontSize: 22, fontWeight: 600, letterSpacing: -0.3, lineHeight: 1.2 }} />
        )}
        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
          {money ? t('console:group.billed') : t('common:common.tokens')}
        </Typography.Text>
      </div>
      {quota > 0 ? (
        <div style={{ marginTop: 8 }}>
          <Progress
            percent={percent}
            status={exceeded ? 'exception' : 'normal'}
            strokeColor={strokeColor}
            size={['100%', 4]}
            showInfo
            format={() => `${percent.toFixed(1)}%`}
          />
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            {t('console:group.usedOfQuota', { used: fmt(used), quota: fmt(quota) })}
          </Typography.Text>
        </div>
      ) : (
        <Typography.Text type="secondary" style={{ display: 'block', marginTop: 8, fontSize: 12 }}>
          {t('console:group.noQuota')}
        </Typography.Text>
      )}
    </div>
  );
}

function MonthUsage({ group }: { group: MyGroup }) {
  const { t } = useTranslation(['console', 'common']);
  const cur = group.currency;
  const mine = (group.user_token_quota || 0) > 0 || (group.user_money_quota || 0) > 0;
  const section = (title: string) => (
    <Typography.Text strong style={{ display: 'block', fontSize: 13, marginBottom: 8 }}>
      {title}
    </Typography.Text>
  );
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      {mine ? (
        <div>
          {section(t('console:group.mine'))}
          <Row gutter={16}>
            <Col span={12}>
              <Meter used={group.user_tokens_used_month || 0} quota={group.user_token_quota || 0} />
            </Col>
            <Col span={12}>
              <Meter used={group.user_money_used_month || 0} quota={group.user_money_quota || 0} money currency={cur} />
            </Col>
          </Row>
        </div>
      ) : null}
      <div>
        {mine ? section(t('console:group.wholeGroup')) : null}
        <Row gutter={16}>
          <Col span={12}>
            <Meter used={group.tokens_used_month || 0} quota={group.token_quota || 0} />
          </Col>
          <Col span={12}>
            <Meter used={group.money_used_month || 0} quota={group.money_quota || 0} money currency={cur} />
          </Col>
        </Row>
      </div>
      <Typography.Text type="secondary" style={{ fontSize: 12 }}>
        {t('console:group.dualHint')}
      </Typography.Text>
    </div>
  );
}

function ReasoningLimits({ group }: { group: MyGroup }) {
  const { t } = useTranslation('common');
  const limits = group.reasoning_limits;
  if (!limits) return null;
  const permission = (allowed: boolean) => t(allowed ? 'reason.allowed' : 'reason.denied');
  return <div style={{ marginTop: 14, lineHeight: 1.9, overflowWrap: 'anywhere' }}>
    <strong>{t('reason.policy')}</strong>
    <div>{t('portal.effort')} · {limits.max_effort
      ? limits.max_effort + ' · ' + t(limits.reject ? 'reason.reject' : 'reason.downgrade')
      : t('adminExt.effortUnlimited')}</div>
    <div>Codex Persistent · {permission(limits.codex_persistent)}</div>
    <div>{t('reason.background')} · {permission(limits.background_persistent)}
      {limits.max_output_tokens ? ' · ' + t('reason.tokens', { count: limits.max_output_tokens }) : null}</div>
    <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('reason.available')}</Typography.Text>
  </div>;
}

export default function Group() {
  const { t } = useTranslation(['console', 'common']);
  const query = useQuery({ queryKey: ['user', 'group'], queryFn: userApi.group });
  const group = query.data;
  const loading = query.isLoading;
  if (group?.personal_only) {
    const currency = group.currency;
    return <div>
      <PageHeader title={t('common:nav.quota')} subtitle={t('common:portal.quotaHint')} />
      <Row gutter={[16, 16]}>
        <Col xs={24} lg={14}>
          <Card className="yz-card" title={t('console:group.monthUsage')}>
            <Row gutter={[16, 16]}>
              <Col xs={24} sm={12}><Meter used={group.user_tokens_used_month} quota={group.user_token_quota} /></Col>
              <Col xs={24} sm={12}><Meter used={group.user_money_used_month} quota={group.user_money_quota} money currency={currency} /></Col>
            </Row>
            {group.shared_limits && <Alert style={{ marginTop: 16 }} type="info" message={t('common:portal.shared')} />}
          </Card>
        </Col>
        <Col xs={24} lg={10}>
          <Card className="yz-card" title={t('common:portal.limits')}>
            <p>{t('console:group.keyMaxConcurrency')} · {group.key_max_concurrency || t('console:group.inheritGroup')}</p>
            <ReasoningLimits group={group} />
            {[5, 24].map(h => {
              const limit = h === 5 ? group.window_5h : group.window_24h;
              return <p key={h}>{t('common:portal.window', { h })} · {limit ? formatMoney(limit, currency) : t('common:common.unlimited')}</p>;
            })}
          </Card>
        </Col>
      </Row>
    </div>;
  }

  return (
    <div>
      <PageHeader title={t('console:group.title')} subtitle={t('console:group.subtitle')} />

      <Card className="yz-card" style={{ marginBottom: 16 }} styles={{ body: { padding: '14px 16px' } }}>
        {loading ? (
          <Skeleton active paragraph={{ rows: 1 }} title={{ width: 160 }} />
        ) : (
          <>
            <div style={{ fontSize: 15, fontWeight: 600, lineHeight: 1.3 }}>{group?.name || '-'}</div>
            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
              {t('console:group.hint')}
            </Typography.Text>
          </>
        )}
      </Card>

      <StatGroup>
        <StatCard
          title={t('console:group.maxConcurrency')}
          value={group && group.max_concurrency > 0 ? formatNumber(group.max_concurrency) : t('common:common.unlimited')}
          icon={<DashboardOutlined />}
          loading={loading}
        />
        <StatCard
          title={t('console:group.keyMaxConcurrency')}
          value={
            group && group.key_max_concurrency > 0 ? formatNumber(group.key_max_concurrency) : t('console:group.inheritGroup')
          }
          icon={<KeyOutlined />}
          loading={loading}
        />
        <StatCard
          title={t('console:group.tokenQuota')}
          value={group && group.token_quota > 0 ? formatTokens(group.token_quota) : t('common:common.unlimited')}
          tooltip={group && group.token_quota > 0 ? formatNumber(group.token_quota) : undefined}
          hint={t('console:group.monthly')}
          icon={<PieChartOutlined />}
          loading={loading}
        />
        <StatCard
          title={t('console:group.moneyQuota')}
          value={group && group.money_quota > 0 ? formatMoney(group.money_quota, group.currency) : t('common:common.unlimited')}
          hint={t('console:group.monthly')}
          icon={<WalletOutlined />}
          loading={loading}
        />
      </StatGroup>

      <Row gutter={[16, 16]}>
        <Col lg={12} xs={24}>
          <Card className="yz-card" title={t('console:group.monthUsage')} style={{ height: '100%' }}>
            {loading || !group ? <Skeleton active paragraph={{ rows: 2 }} /> : <>
              <MonthUsage group={group} />
              <ReasoningLimits group={group} />
            </>}
          </Card>
        </Col>
        <Col lg={12} xs={24}>
          <Card className="yz-card" title={t('console:group.modelGroups')} style={{ height: '100%' }}>
            {loading || !group ? (
              <Skeleton active paragraph={{ rows: 3 }} />
            ) : group.model_groups.length === 0 ? (
              <Alert type="info" showIcon message={t('console:group.allModels')} />
            ) : (
              <List
                dataSource={group.model_groups}
                split
                renderItem={(mg) => (
                  <List.Item key={mg.id} style={{ paddingInline: 0, alignItems: 'flex-start' }}>
                    <List.Item.Meta
                      avatar={
                        <span
                          style={{
                            display: 'inline-flex',
                            alignItems: 'center',
                            justifyContent: 'center',
                            width: 28,
                            height: 28,
                            borderRadius: 4,
                            border: '1px solid var(--yz-border)',
                            background: 'var(--yz-track)',
                            color: 'var(--yz-text-secondary)',
                            fontSize: 14,
                          }}
                        >
                          <AppstoreOutlined />
                        </span>
                      }
                      title={
                        <span style={{ display: 'inline-flex', alignItems: 'baseline', gap: 8 }}>
                          <Typography.Text strong>{mg.name}</Typography.Text>
                          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                            {t('console:group.modelsCount', { count: mg.models?.length ?? 0 })}
                          </Typography.Text>
                        </span>
                      }
                      description={<ModelTags models={mg.models ?? []} />}
                    />
                  </List.Item>
                )}
              />
            )}
            <Typography.Text type="secondary" style={{ display: 'block', marginTop: 12, fontSize: 12 }}>
              {t('console:group.dispatchHint')}
            </Typography.Text>
          </Card>
        </Col>
      </Row>
    </div>
  );
}
