import { useRef, useState } from 'react';
import { Alert, Button, Card, Col, Input, Modal, Row, Select, Space, Tag, Typography, message } from 'antd';
import { GiftOutlined, SendOutlined, StopOutlined, ClearOutlined } from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { userApi } from '@/api';
import { PageHeader } from '@/components';
import { useSiteStore } from '@/stores/site';
import { formatMoney } from '@/utils/format';

interface ChatMsg {
  role: 'user' | 'assistant';
  content: string;
  ttftMs?: number;
  totalMs?: number;
}

export default function Playground() {
  const { t } = useTranslation('common');
  const qc = useQueryClient();
  const baseUrl = useSiteStore((s) => s.baseUrl);
  const balanceEnabled = useSiteStore((s) => s.balanceEnabled);
  const currency = useSiteStore((s) => s.currency);

  const modelsQ = useQuery({ queryKey: ['user', 'models'], queryFn: userApi.models });
  const annQ = useQuery({ queryKey: ['user', 'announcements'], queryFn: userApi.announcements });
  const balQ = useQuery({ queryKey: ['user', 'balance'], queryFn: userApi.balance, enabled: balanceEnabled, retry: false });

  const textModels = (modelsQ.data?.models ?? []).filter((m) => m.type === 'text' || m.kind === 'virtual');
  const [model, setModel] = useState<string>('');
  const [apiKey, setApiKey] = useState<string>('');
  const [systemPrompt, setSystemPrompt] = useState<string>('');
  const [input, setInput] = useState<string>('');
  const [messages, setMessages] = useState<ChatMsg[]>([]);
  const [streaming, setStreaming] = useState(false);
  const abortRef = useRef<AbortController | null>(null);

  // Redeem code modal
  const [redeemOpen, setRedeemOpen] = useState(false);
  const [redeemCode, setRedeemCode] = useState('');
  const redeemMut = useMutation({
    mutationFn: (code: string) => userApi.redeem(code),
    onSuccess: (res) => {
      if (res.balance_unavailable || typeof res.balance !== 'number') {
        message.success(
          t('playground.redeemSuccessUnavailable', {
            credited: formatMoney(res.credited, res.currency),
          }),
        );
        qc.setQueryData(['user', 'balance'], undefined);
      } else {
        message.success(
          t('playground.redeemSuccess', {
            credited: formatMoney(res.credited, res.currency),
            balance: formatMoney(res.balance, res.currency),
          }),
        );
      }
      setRedeemCode('');
      setRedeemOpen(false);
      void qc.invalidateQueries({ queryKey: ['user', 'balance'] });
    },
  });

  const activeModel = model || textModels[0]?.name || '';

  const sendMessage = async () => {
    const prompt = input.trim();
    if (!prompt || streaming) return;
    if (!apiKey.trim()) {
      message.warning(t('playground.needApiKey'));
      return;
    }
    if (!activeModel) {
      message.warning(t('playground.noTextModel'));
      return;
    }

    const nextHistory: ChatMsg[] = [...messages, { role: 'user', content: prompt }];
    setMessages([...nextHistory, { role: 'assistant', content: '' }]);
    setInput('');
    setStreaming(true);

    const apiMsgs: { role: string; content: string }[] = [];
    if (systemPrompt.trim()) apiMsgs.push({ role: 'system', content: systemPrompt.trim() });
    for (const m of nextHistory) apiMsgs.push({ role: m.role, content: m.content });

    const ctrl = new AbortController();
    abortRef.current = ctrl;
    const t0 = performance.now();
    let ttftMs: number | undefined;
    let acc = '';

    try {
      const resp = await fetch(`${baseUrl}/chat/completions`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          Authorization: `Bearer ${apiKey.trim()}`,
        },
        body: JSON.stringify({ model: activeModel, stream: true, messages: apiMsgs }),
        signal: ctrl.signal,
      });
      if (!resp.ok || !resp.body) {
        const errText = await resp.text();
        throw new Error(`HTTP ${resp.status}: ${errText.slice(0, 300)}`);
      }
      const reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buf = '';
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        const lines = buf.split('\n');
        buf = lines.pop() ?? '';
        for (const rawLine of lines) {
          const line = rawLine.trim();
          if (!line.startsWith('data:')) continue;
          const data = line.slice(5).trim();
          if (!data || data === '[DONE]') continue;
          try {
            const ev = JSON.parse(data) as {
              choices?: { delta?: { content?: string; reasoning_content?: string } }[];
            };
            const d = ev.choices?.[0]?.delta;
            const piece = d?.content ?? d?.reasoning_content ?? '';
            if (piece) {
              if (ttftMs === undefined) ttftMs = Math.round(performance.now() - t0);
              acc += piece;
              setMessages((prev) => {
                const cp = [...prev];
                cp[cp.length - 1] = { role: 'assistant', content: acc, ttftMs };
                return cp;
              });
            }
          } catch {
            // ignore non-JSON chunk
          }
        }
      }
      const totalMs = Math.round(performance.now() - t0);
      setMessages((prev) => {
        const cp = [...prev];
        cp[cp.length - 1] = { role: 'assistant', content: acc || t('playground.emptyReply'), ttftMs, totalMs };
        return cp;
      });
      if (balanceEnabled) void qc.invalidateQueries({ queryKey: ['user', 'balance'] });
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      if (msg.includes('AbortError')) return;
      setMessages((prev) => {
        const cp = [...prev];
        cp[cp.length - 1] = { role: 'assistant', content: `${t('playground.errorPrefix')} ${msg}` };
        return cp;
      });
    } finally {
      setStreaming(false);
      abortRef.current = null;
    }
  };

  return (
    <div>
      <PageHeader
        title={t('playground.title')}
        subtitle={t('playground.subtitle')}
        extra={
          balanceEnabled ? (
            <Space>
              {balQ.isError ? (
                <Tag
                  color="warning"
                  style={{ fontSize: 13, padding: '4px 10px', cursor: 'pointer' }}
                  onClick={() => void balQ.refetch()}
                >
                  {t('playground.balanceUnavailable')}
                </Tag>
              ) : typeof balQ.data?.balance === 'number' ? (
                <Tag color="blue" style={{ fontSize: 13, padding: '4px 10px' }}>
                  {t('playground.balanceTag', { amount: formatMoney(balQ.data.balance, balQ.data.currency || currency) })}
                </Tag>
              ) : (
                <Tag color="blue" style={{ fontSize: 13, padding: '4px 10px' }}>
                  {t('playground.balanceTag', { amount: '...' })}
                </Tag>
              )}
              <Button icon={<GiftOutlined />} onClick={() => setRedeemOpen(true)}>
                {t('playground.redeemBtn')}
              </Button>
            </Space>
          ) : null
        }
      />

      {(annQ.data?.items ?? []).length > 0 ? (
        <Space direction="vertical" style={{ width: '100%', marginBottom: 16 }} size={8}>
          {(annQ.data?.items ?? []).slice(0, 3).map((a) => (
            <Alert key={a.id} type={a.level} showIcon message={a.title} description={a.content} closable />
          ))}
        </Space>
      ) : null}

      <Card className="yz-card" style={{ marginBottom: 16 }}>
        <Row gutter={[16, 12]}>
          <Col xs={24} md={8}>
            <Typography.Text type="secondary" style={{ display: 'block', marginBottom: 4 }}>
              {t('playground.modelLabel')}
            </Typography.Text>
            <Select
              showSearch
              style={{ width: '100%' }}
              value={activeModel || undefined}
              onChange={setModel}
              placeholder={t('playground.modelPlaceholder')}
              options={textModels.map((m) => ({ value: m.name, label: m.name }))}
            />
          </Col>
          <Col xs={24} md={8}>
            <Typography.Text type="secondary" style={{ display: 'block', marginBottom: 4 }}>
              {t('playground.apiKeyLabel')}
            </Typography.Text>
            <Input.Password
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              placeholder={t('playground.apiKeyPlaceholder')}
            />
          </Col>
          <Col xs={24} md={8}>
            <Typography.Text type="secondary" style={{ display: 'block', marginBottom: 4 }}>
              {t('playground.systemPromptLabel')}
            </Typography.Text>
            <Input
              value={systemPrompt}
              onChange={(e) => setSystemPrompt(e.target.value)}
              placeholder={t('playground.systemPromptPlaceholder')}
            />
          </Col>
        </Row>
      </Card>

      <Card className="yz-card">
        <div style={{ minHeight: 320, maxHeight: 520, overflowY: 'auto', marginBottom: 16, paddingRight: 4 }}>
          {messages.length === 0 ? (
            <Typography.Text type="secondary">{t('playground.emptyHint')}</Typography.Text>
          ) : (
            <Space direction="vertical" style={{ width: '100%' }} size={12}>
              {messages.map((m, i) => (
                <div
                  key={i}
                  style={{
                    padding: '10px 14px',
                    borderRadius: 10,
                    border: '1px solid var(--yz-border)',
                    background: m.role === 'assistant' ? 'rgba(24, 144, 255, 0.05)' : 'transparent',
                  }}
                >
                  <Space size={8} style={{ marginBottom: 4 }}>
                    <Tag color={m.role === 'assistant' ? 'blue' : 'default'}>{m.role === 'assistant' ? activeModel : 'You'}</Tag>
                    {m.ttftMs !== undefined ? <Typography.Text type="secondary" style={{ fontSize: 12 }}>TTFT {m.ttftMs}ms</Typography.Text> : null}
                    {m.totalMs !== undefined ? (
                      <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                        {t('playground.totalMs', { ms: m.totalMs })}
                      </Typography.Text>
                    ) : null}
                  </Space>
                  <div style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word', lineHeight: 1.6 }}>{m.content}</div>
                </div>
              ))}
            </Space>
          )}
        </div>

        <Space.Compact style={{ width: '100%' }}>
          <Input.TextArea
            autoSize={{ minRows: 2, maxRows: 5 }}
            value={input}
            onChange={(e) => setInput(e.target.value)}
            onPressEnter={(e) => {
              if (!e.shiftKey) {
                e.preventDefault();
                void sendMessage();
              }
            }}
            placeholder={t('playground.inputPlaceholder')}
          />
        </Space.Compact>
        <div style={{ display: 'flex', justifyContent: 'space-between', marginTop: 10 }}>
          <Button icon={<ClearOutlined />} onClick={() => setMessages([])} disabled={streaming || messages.length === 0}>
            {t('playground.clearChat')}
          </Button>
          {streaming ? (
            <Button danger icon={<StopOutlined />} onClick={() => abortRef.current?.abort()}>
              {t('playground.stop')}
            </Button>
          ) : (
            <Button type="primary" icon={<SendOutlined />} onClick={() => void sendMessage()}>
              {t('playground.send')}
            </Button>
          )}
        </div>
      </Card>

      <Modal title={t('playground.redeemTitle')} open={redeemOpen} onCancel={() => setRedeemOpen(false)} footer={null} destroyOnClose>
        <Space direction="vertical" style={{ width: '100%' }} size={12}>
          <Input
            placeholder={t('playground.redeemPlaceholder')}
            value={redeemCode}
            onChange={(e) => setRedeemCode(e.target.value)}
            onPressEnter={() => redeemCode.trim() && redeemMut.mutate(redeemCode.trim())}
          />
          <Button
            type="primary"
            block
            loading={redeemMut.isPending}
            disabled={!redeemCode.trim()}
            onClick={() => redeemMut.mutate(redeemCode.trim())}
          >
            {t('playground.redeemNow')}
          </Button>
        </Space>
      </Modal>
    </div>
  );
}
