import { useState } from 'react';
import { Button, Descriptions, Drawer, Segmented, Space, Tag, Timeline, Typography, Tooltip } from 'antd';
import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { logsApi } from '@/api';
import { useSiteStore } from '@/stores/site';
import { isWriteAdmin, useAuthStore } from '@/stores/auth';
import { NeutralTag, ProtocolTag, ProviderAvatar, ResultTag, SectionTitle, StatusCodeTag, TypeTag, UsageStatusTag } from '@/components';
import ForwardedEffort from '@/components/ForwardedEffort';
import { useIsMobile } from '@/hooks/useMediaQuery';
import type { CallLog, LogAttempt } from '@/types';
import { formatDateTime, formatMs, formatNumber, formatMoney } from '@/utils/format';

interface Props {
  open: boolean;
  log: CallLog | null;
  onClose: () => void;
}

function Secondary({ children }: { children: React.ReactNode }) {
  return <Typography.Text type="secondary">{children}</Typography.Text>;
}

interface ConvTurn {
  role: string;
  text: string;
}

function extractConversation(reqBody?: string, respBody?: string): ConvTurn[] {
  const turns: ConvTurn[] = [];
  const toText = (c: unknown): string => {
    if (typeof c === 'string') return c;
    if (Array.isArray(c)) {
      return c
        .map((p) => {
          if (typeof p === 'string') return p;
          if (p && typeof p === 'object') {
            const o = p as Record<string, unknown>;
            if (typeof o.text === 'string') return o.text;
            if (typeof o.content === 'string') return o.content;
            if (o.type === 'tool_use') return `[tool_use: ${String(o.name ?? '')}] ${JSON.stringify(o.input ?? {})}`;
            if (o.type === 'tool_result') return `[tool_result] ${toText(o.content)}`;
            return JSON.stringify(o);
          }
          return '';
        })
        .filter(Boolean)
        .join('\n');
    }
    return c ? JSON.stringify(c) : '';
  };
  if (reqBody) {
    try {
      const parsed = JSON.parse(reqBody) as Record<string, unknown>;
      if (parsed.system) turns.push({ role: 'system', text: toText(parsed.system) });
      if (typeof parsed.instructions === 'string') turns.push({ role: 'system', text: parsed.instructions });
      if (Array.isArray(parsed.messages)) {
        for (const m of parsed.messages) {
          if (m && typeof m === 'object') {
            const mo = m as Record<string, unknown>;
            turns.push({ role: String(mo.role ?? 'user'), text: toText(mo.content) });
          }
        }
      } else if (typeof parsed.input === 'string') {
        turns.push({ role: 'user', text: parsed.input });
      } else if (Array.isArray(parsed.input)) {
        for (const m of parsed.input) {
          if (m && typeof m === 'object') {
            const mo = m as Record<string, unknown>;
            turns.push({ role: String(mo.role ?? 'user'), text: toText(mo.content ?? mo.text) });
          }
        }
      }
    } catch {
      // non-JSON or truncated body
    }
  }
  if (respBody) {
    try {
      const parsed = JSON.parse(respBody) as Record<string, unknown>;
      if (Array.isArray(parsed.choices) && parsed.choices[0]) {
        const ch = parsed.choices[0] as { message?: { role?: string; content?: unknown } };
        if (ch.message) turns.push({ role: ch.message.role || 'assistant', text: toText(ch.message.content) });
      } else if (Array.isArray(parsed.content)) {
        turns.push({ role: 'assistant', text: toText(parsed.content) });
      } else if (typeof parsed.output_text === 'string') {
        turns.push({ role: 'assistant', text: parsed.output_text });
      }
    } catch {
      // SSE stream text fallback: extract content deltas cleanly
      const deltas: string[] = [];
      for (const line of respBody.split('\n')) {
        if (!line.startsWith('data:')) continue;
        const d = line.slice(5).trim();
        if (!d || d === '[DONE]') continue;
        try {
          const ev = JSON.parse(d) as Record<string, unknown>;
          const ch = (ev.choices as { delta?: { content?: string } }[] | undefined)?.[0];
          if (ch?.delta?.content) deltas.push(ch.delta.content);
          const delta = ev.delta as { text?: string } | undefined;
          if (delta?.text) deltas.push(delta.text);
        } catch {
          // ignore
        }
      }
      if (deltas.length) turns.push({ role: 'assistant', text: deltas.join('') });
    }
  }
  return turns;
}

export default function LogDetailDrawer({ open, log, onClose }: Props) {
  const { t } = useTranslation(['logs', 'common']);
  const canWrite = useAuthStore((s) => isWriteAdmin(s.user));
  const currency = useSiteStore((s) => s.currency);
  const mobile = useIsMobile();
  const dash = '-';
  const [loadBody, setLoadBody] = useState(false);
  const [bodyView, setBodyView] = useState<'conversation' | 'raw'>('conversation');
  const bodyQuery = useQuery({
    queryKey: ['admin', 'logs', log?.id, 'body'],
    queryFn: () => logsApi.body(log!.id),
    enabled: open && !!log?.id && loadBody,
  });
  const convTurns = bodyQuery.data?.available
    ? extractConversation(bodyQuery.data.request_body, bodyQuery.data.response_body)
    : [];

  const tokensNode = (v: number) =>
    log?.usage_status === 'none' || (log?.usage_status !== 'partial' && log?.tokens_known === false) ? (
      <UsageStatusTag status={log?.usage_status ?? 'unknown'} estPrompt={log?.est_prompt_tokens} />
    ) : (
      <span>
        {formatNumber(v)}
        {log?.usage_status === 'partial' ? (
          <span style={{ marginLeft: 6 }}>
            <UsageStatusTag status="partial" />
          </span>
        ) : null}
      </span>
    );

  const attempts: LogAttempt[] = log?.attempts ?? [];

  return (
    <Drawer
      open={open}
      onClose={onClose}
      width={mobile ? '100%' : 640}
      destroyOnClose
      title={
        <Space size={8}>
          <span>{t('logs:detail.title')}</span>
          {log ? <ResultTag result={log.result} code={log.status_code} /> : null}
        </Space>
      }
    >
      {log ? (
        <div>
          <SectionTitle>{t('logs:detail.basic')}</SectionTitle>
          <Descriptions bordered size="small" column={mobile ? 1 : 2}>
            <Descriptions.Item label={t('common:common.requestId')} span={2}>
              <Typography.Text className="yz-mono" copyable={{ text: log.request_id }}>
                {log.request_id || dash}
              </Typography.Text>
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.time')}>{formatDateTime(log.created_at)}</Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.clientIp')}>
              <span className="yz-mono">{log.client_ip || dash}</span>
            </Descriptions.Item>
            <Descriptions.Item label={t('logs:columns.client')}>{log.client ? <NeutralTag>{log.client}</NeutralTag> : dash}</Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.userAgent')}>
              <Typography.Text className="yz-mono" ellipsis={{ tooltip: log.user_agent }} style={{ maxWidth: 260, fontSize: 12 }}>
                {log.user_agent || dash}
              </Typography.Text>
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.user')}>{log.username || dash}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.userGroup')}>{log.group_name || dash}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.apiKey')} span={2}>
              {log.api_key_name || dash}
            </Descriptions.Item>
          </Descriptions>

          <SectionTitle>{t('logs:detail.routing')}</SectionTitle>
          <Descriptions bordered size="small" column={mobile ? 1 : 2}>
            <Descriptions.Item label={t('common:common.provider')}>
              {log.provider ? (
                <Space size={6}>
                  <ProviderAvatar provider={log.provider} size={18} />
                  <span>{log.provider}</span>
                </Space>
              ) : (
                dash
              )}
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.account')}>{log.account_name || dash}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.requestModel')}>{log.request_model || dash}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.upstreamModel')}>{log.upstream_model || dash}</Descriptions.Item>
            {log.requested_effort && <Descriptions.Item label={t('common:reason.requested')}>{log.requested_effort}</Descriptions.Item>}
            {log.effective_effort && <Descriptions.Item label={t('common:reason.effective')}><ForwardedEffort log={log} /></Descriptions.Item>}
            <Descriptions.Item label={t('common:common.modelGroup')}>{log.model_group || dash}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.apiType')}>
              {log.api_type ? <TypeTag type={log.api_type} /> : dash}
            </Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.clientProtocol')}>
              {log.client_protocol ? <ProtocolTag protocol={log.client_protocol} /> : dash}
            </Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.upstreamProtocol')}>
              {log.upstream_protocol ? <ProtocolTag protocol={log.upstream_protocol} /> : dash}
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.stream')}>
              {log.stream ? t('common:common.yes') : t('common:common.no')}
            </Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.routeLabel')}>
              {log.route_label ? <NeutralTag>{log.route_label}</NeutralTag> : dash}
            </Descriptions.Item>
          </Descriptions>

          <SectionTitle>{t('logs:detail.performance')}</SectionTitle>
          <Descriptions bordered size="small" column={mobile ? 1 : 2}>
            <Descriptions.Item label={t('common:common.promptTokens')}>{tokensNode(log.prompt_tokens)}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.completionTokens')}>
              {tokensNode(log.completion_tokens)}
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.totalTokens')}>
              {tokensNode(log.total_tokens)}
              {log.usage_corrected ? (
                <Tooltip title={t('common:usageStatus.correctedHint')}>
                  <span style={{ marginLeft: 6 }}>
                    <NeutralTag>{t('common:usageStatus.corrected')}</NeutralTag>
                  </span>
                </Tooltip>
              ) : null}
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.cachedTokens')}>{tokensNode(log.cached_tokens)}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.result')}>
              <ResultTag result={log.result} code={log.status_code} />
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.statusCode')}>
              <StatusCodeTag code={log.status_code} />
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.cost')}>
              {log.cost_unverified ? (
                <Tooltip title={t('logs:costUnverified')}>
                  <NeutralTag>{t('logs:unverified')}</NeutralTag>
                </Tooltip>
              ) : log.cost_known === false && (log.cost ?? 0) > 0 ? (
                <Tooltip title={t('logs:costPartial')}>
                  <span style={{ borderBottom: '1px dotted currentColor', cursor: 'help' }}>≥ {formatMoney(log.cost ?? 0, currency)}</span>
                </Tooltip>
              ) : log.cost_known === false && log.total_tokens > 0 ? (
                <Tooltip title={t('logs:costUnpriced')}>
                  <NeutralTag>{t('logs:unpriced')}</NeutralTag>
                </Tooltip>
              ) : (
                formatMoney(log.cost ?? 0, currency)
              )}
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.bill')}>
              {log.cost_unverified ? (
                '-'
              ) : (
                <span style={{ fontVariantNumeric: 'tabular-nums' }}>
                  {log.cost_known === false ? '≥ ' : ''}
                  {formatMoney(log.bill ?? 0, currency)}
                  {log.bill_factor ? (
                    <span style={{ color: 'var(--yz-text-secondary)', marginLeft: 6 }}>×{log.bill_factor}</span>
                  ) : null}
                </span>
              )}
            </Descriptions.Item>
            <Descriptions.Item label={t('common:common.totalLatency')}>{formatMs(log.latency_ms)}</Descriptions.Item>
            <Descriptions.Item label={t('common:common.upstreamLatency')}>{formatMs(log.upstream_latency_ms)}</Descriptions.Item>
            {log.failure_stage && (
              <Descriptions.Item span={2} label={t('logs:diag.stage')}>
                {t(`logs:stages.${log.failure_stage}`, { defaultValue: log.failure_stage })}
              </Descriptions.Item>
            )}
            <Descriptions.Item label={t('logs:diag.upload')}>{formatMs(log.body_read_ms)}</Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.queueWait')}>
              <Tooltip title={t('logs:detail.queueWaitHint')}>
                <span style={{ borderBottom: '1px dotted currentColor', cursor: 'help' }}>{formatMs(log.queue_wait_ms ?? 0)}</span>
              </Tooltip>
            </Descriptions.Item>
            <Descriptions.Item label={t('logs:diag.header')}>{formatMs(log.header_wait_ms || undefined)}</Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.firstByte')}>
              <Tooltip title={t('logs:detail.firstByteHint')}>
                <span style={{ borderBottom: '1px dotted currentColor', cursor: 'help' }}>{formatMs(log.first_byte_ms || undefined)}</span>
              </Tooltip>
            </Descriptions.Item>
            <Descriptions.Item label={t('logs:diag.event')}>{formatMs(log.first_event_ms || undefined)}</Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.firstContent')}>
              <Tooltip title={t('logs:detail.firstContentHint')}>
                <span style={{ borderBottom: '1px dotted currentColor', cursor: 'help' }}>{log.first_content_ms ? formatMs(log.first_content_ms) : '-'}</span>
              </Tooltip>
            </Descriptions.Item>
            <Descriptions.Item label={t('logs:detail.clientWrite')}>
              <Tooltip title={t('logs:detail.clientWriteHint')}>
                <span style={{ borderBottom: '1px dotted currentColor', cursor: 'help' }}>{formatMs(log.client_write_ms ?? 0)}</span>
              </Tooltip>
            </Descriptions.Item>
          </Descriptions>

          <SectionTitle extra={<Secondary>{t('logs:detail.attemptsCount', { count: attempts.length })}</Secondary>}>
            {t('logs:detail.attempts')}
          </SectionTitle>
          {attempts.length ? (
            <Timeline
              style={{ marginTop: 8 }}
              items={attempts.map((a, i) => ({
                key: `${a.account_id}-${i}`,
                color: a.status_code && a.status_code < 400 ? 'green' : 'red',
                children: (
                  <div>
                    <Space size={6} wrap>
                      <ProviderAvatar provider={a.provider} size={18} />
                      <Typography.Text strong>{a.account_name || `#${a.account_id}`}</Typography.Text>
                      <Secondary>({a.provider || dash})</Secondary>
                      <Secondary>·</Secondary>
                      <span>{a.model || dash}</span>
                      {a.effective_effort && (
                        <Secondary>{a.requested_effort && a.requested_effort !== a.effective_effort
                          ? `${a.requested_effort} → ${a.effective_effort}` : a.effective_effort}</Secondary>
                      )}
                      {a.protocol ? (
                        <>
                          <Secondary>·</Secondary>
                          <ProtocolTag protocol={a.protocol} />
                        </>
                      ) : null}
                    </Space>
                    <div style={{ marginTop: 4, fontSize: 12 }}>
                      <Space size={8} wrap>
                        {a.status_code ? <StatusCodeTag code={a.status_code} /> : <Secondary>{t('logs:diag.noHeaders')}</Secondary>}
                        <Secondary>{formatMs(a.latency_ms)}</Secondary>
                        {a.error ? (
                          <Typography.Text type="danger" style={{ fontSize: 12, wordBreak: 'break-all' }}>
                            {a.error}
                          </Typography.Text>
                        ) : null}
                      </Space>
                    </div>
                  </div>
                ),
              }))}
            />
          ) : (
            <Secondary>{t('logs:detail.noAttempts')}</Secondary>
          )}

          {log.error ? (
            <>
              <SectionTitle>{t('common:common.error')}</SectionTitle>
              <div className="yz-code-block">{log.error}</div>
            </>
          ) : null}

          {canWrite ? (
            <>
              <SectionTitle
                extra={
                  !loadBody ? (
                    <Button size="small" onClick={() => setLoadBody(true)}>
                      {t('common:adminExt.loadEsBody')}
                    </Button>
                  ) : (
                    <Segmented
                      size="small"
                      value={bodyView}
                      onChange={(v) => setBodyView(v as 'conversation' | 'raw')}
                      options={[
                        { label: t('common:adminExt.conversationView'), value: 'conversation' },
                        { label: t('common:adminExt.rawView'), value: 'raw' },
                      ]}
                    />
                  )
                }
              >
                {t('common:adminExt.esBodyTitle')}
              </SectionTitle>
              {loadBody ? (
                bodyQuery.isLoading ? (
                  <Secondary>{t('common:adminExt.loading')}</Secondary>
                ) : bodyQuery.data?.available ? (
                  bodyView === 'conversation' && convTurns.length > 0 ? (
                    <Space direction="vertical" style={{ width: '100%' }} size={8}>
                      {convTurns.map((turn, idx) => (
                        <div
                          key={idx}
                          style={{
                            padding: '8px 12px',
                            borderRadius: 8,
                            border: '1px solid var(--yz-border)',
                            background: turn.role === 'assistant' ? 'var(--yz-bg-subtle, rgba(24,144,255,0.06))' : 'transparent',
                          }}
                        >
                          <Tag color={turn.role === 'assistant' ? 'blue' : turn.role === 'system' ? 'purple' : 'default'}>
                            {turn.role}
                          </Tag>
                          <div style={{ whiteSpace: 'pre-wrap', marginTop: 4, fontSize: 13, wordBreak: 'break-word' }}>
                            {turn.text}
                          </div>
                        </div>
                      ))}
                    </Space>
                  ) : (
                    <Space direction="vertical" style={{ width: '100%' }} size={8}>
                      <Typography.Text strong>
                        Request {bodyQuery.data.request_truncated ? t('common:adminExt.truncated') : ''}
                      </Typography.Text>
                      <div className="yz-code-block" style={{ maxHeight: 240, overflow: 'auto' }}>
                        {bodyQuery.data.request_body || '-'}
                      </div>
                      <Typography.Text strong>
                        Response {bodyQuery.data.response_truncated ? t('common:adminExt.truncated') : ''}
                      </Typography.Text>
                      <div className="yz-code-block" style={{ maxHeight: 240, overflow: 'auto' }}>
                        {bodyQuery.data.response_body || '-'}
                      </div>
                    </Space>
                  )
                ) : (
                  <Secondary>{bodyQuery.data?.error || t('common:adminExt.esUnavailable')}</Secondary>
                )
              ) : (
                <Secondary>{t('common:adminExt.esClickHint')}</Secondary>
              )}
            </>
          ) : null}
        </div>
      ) : null}
    </Drawer>
  );
}
