import { useUserModels } from './models/useUserModels';
import { useEffect, useRef, useState } from 'react';
import { Alert, Button, Card, Col, Input, InputNumber, Segmented, Row, Select, Space, Tag, Typography, message } from 'antd';
import { PaperClipOutlined, SendOutlined, StopOutlined, ClearOutlined } from '@ant-design/icons';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { userApi } from '@/api';
import { PageHeader } from '@/components';
import { useSiteStore } from '@/stores/site';
import { useSearchParams } from 'react-router-dom';
import { BalanceLink, RedeemButton } from './BalanceControls';
import { effortChoices, hasCodexPersistent } from './models/reasoning';
import { play, removeTurn, attachmentTypes, type ChatMsg } from './playgroundRequest';

export default function Playground() {
  const { t } = useTranslation('common');
  const qc = useQueryClient();
  const baseUrl = useSiteStore((s) => s.baseUrl);
  const balanceEnabled = useSiteStore((s) => s.balanceEnabled);
  const [params] = useSearchParams();

  const modelsQ = useUserModels();
  const annQ = useQuery({ queryKey: ['user', 'announcements'], queryFn: userApi.announcements });
  const textModels = (modelsQ.data?.models ?? []).filter((m) => m.type === 'text' && (!m.protocols || m.protocols.some(p => ['openai-completions', 'openai-responses', 'anthropic-messages', 'gemini-generate'].includes(p))));
  const [model, setModel] = useState(params.get('model') || '');
  const [apiKey, setApiKey] = useState<string>('');
  const [systemPrompt, setSystemPrompt] = useState<string>('');
  const [input, setInput] = useState<string>('');
  const [messages, setMessages] = useState<ChatMsg[]>([]);
  const [streaming, setStreaming] = useState(false);
  const abortRef = useRef<AbortController | null>(null);

  const requested = params.get('protocol');
  const [proto, setProto] = useState(requested === 'responses' ? 'Responses' :
    requested === 'anthropic-messages' ? 'Messages' : requested === 'gemini-generate' ? 'Gemini' : 'Chat');
  const [file, setFile] = useState<File>();
  const [limit, setLimit] = useState<number>();
  const [effort, setEffort] = useState<string>();
  const picker = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (!model && textModels.length) setModel(textModels[0].name);
  }, [model, textModels]);
  const current = textModels.find(m => m.name === model) ?? (!model ? textModels[0] : undefined);
  const activeModel = current?.name || '';
  const protocols = current?.protocols ?? ['openai-completions'];
  const available = ['Chat', 'Responses', 'Messages', 'Gemini'].filter((_, i) =>
    protocols.includes(['openai-completions', 'openai-responses', 'anthropic-messages', 'gemini-generate'][i]));
  const protocol = available.includes(proto) ? proto : available[0];
  const responses = protocol === 'Responses';
  const native = protocol === 'Messages' ? 'anthropic-messages' : protocol === 'Gemini' ? 'gemini-generate' : undefined;
  const choices = effortChoices(current, native ?? (responses ? 'openai-responses' : 'openai-completions'));
  const routes = native ? [] : (current?.profiles ?? []).filter(p => responses ? !p.chat_only : p.chat);
  const [local, setLocal] = useState('');
  const [previous, setPrevious] = useState<string>();
  const modes = responses ? ['local_history', 'local_frames'].filter(f => routes.some(r => r.features.includes(f))) : [];
  useEffect(() => () => {
    if (previous) void removeTurn(baseUrl, apiKey, previous).then(ok => { if (!ok) message.warning(t('probe.deleteWarning')); });
  }, [previous, baseUrl, apiKey]);
  const fixed = choices.map(c => c.value);
  const persistent = available.includes('Responses') && current?.profiles?.some(hasCodexPersistent);
  const automatic = responses ? [...new Set(routes.flatMap(p => p.automatic ?? []))] : [];
  const special = [
    ...(routes.some(p => p.ultra_effort) ? [{ value: 'ultra', label: 'Ultra' }] : []),
    ...(responses && persistent ? [{ value: 'persistent', label: 'Codex Persistent' }] : []),
  ];
  const selected = !local && !file && effort && (fixed.includes(effort) || special.some(v => v.value === effort)) ? effort : undefined;
  const types = local ? (local === 'local_frames' ? ['video/mp4'] : []) : native ? [] : attachmentTypes(current, responses);
  const video = local !== 'local_frames' && file?.type === 'video/mp4';
  const reset = () => { setLocal(''); setPrevious(undefined); setMessages([]); setFile(undefined); setEffort(undefined); setLimit(undefined); };
  useEffect(() => () => abortRef.current?.abort(), []);

  const sendMessage = async () => {
    const prompt = input.trim();
    if (!prompt || abortRef.current) return;
    if (!apiKey.trim()) return void message.warning(t('playground.needApiKey'));
    if (!activeModel) return void message.warning(t('playground.noTextModel'));
    if (local && !modes.includes(local)) return void message.warning(t('probe.unavailable'));
    if (local === 'local_frames' && !file) return void message.warning(t('probe.frames'));
    if (file && !types.includes(file.type)) return void message.warning(t('portal.fileLimit'));
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    const turn: ChatMsg = { role: 'user', content: file ? file.name + '\n' + prompt : prompt, transient: true };
    const update = (content: string, transient = true, totalMs?: number) =>
      setMessages([...messages, { ...turn, transient }, { role: 'assistant', content, ttftMs, totalMs, transient }]);
    let ttftMs: number | undefined;
    let acc = '';
    const start = performance.now();
    update('');
    setInput('');
    setStreaming(true);
    try {
      await play({ baseUrl, model: activeModel, key: apiKey.trim(), prompt, system: video ? '' : systemPrompt, file, limit: video ? undefined : limit,
        local, previous, resume: (id, atLimit) => {
          if (ctrl.signal.aborted) { if (id) void removeTurn(baseUrl, apiKey, id); return; }
          setPrevious(id);
          if (!id) message.warning(t(atLimit ? 'probe.turnLimit' : 'probe.unavailable'));
        },
        effort: selected, responses, native, history: messages, signal: ctrl.signal, interrupted: t('portal.interrupted'),
        cleanupWarning: () => message.warning(t('portal.cleanup'), 10),
        emit: text => {
          if (!native && !video && !local) ttftMs ??= Math.round(performance.now() - start);
          acc += text;
          update(acc);
        },
      });
      update(acc || t('playground.emptyReply'), !!file || !acc || !!local, Math.round(performance.now() - start));
    } catch (err) {
      const reason = ctrl.signal.aborted ? t('portal.stopped') : t('playground.errorPrefix') + ' ' +
        (err instanceof Error && (err.message.startsWith('HTTP ') || err.message === t('portal.interrupted')) ? err.message : t('portal.interrupted'));
      update((acc ? acc + '\n' : '') + reason);
    } finally {
      abortRef.current = null;
      setStreaming(false);
      setFile(undefined);
      void qc.invalidateQueries({ queryKey: ['user'] });
    }
  };

  return (
    <div>
      <PageHeader
        title={t('playground.title')}
        subtitle={t('playground.subtitle')}
        extra={balanceEnabled ? <Space wrap><BalanceLink inline /><RedeemButton /></Space> : null}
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
              disabled={streaming} onChange={name => { reset(); setModel(name); setProto('Chat'); }}
              placeholder={t('playground.modelPlaceholder')}
              options={textModels.map((m) => ({ value: m.name, label: m.name }))}
            />
          </Col>
          <Col xs={24} md={8}>
            <Typography.Text type="secondary" style={{ display: 'block', marginBottom: 4 }}>
              {t('playground.apiKeyLabel')}
            </Typography.Text>
            <Input.Password
              disabled={streaming} autoComplete="off" value={apiKey}
              onChange={(e) => { setPrevious(undefined); setMessages([]); setApiKey(e.target.value); }}
              placeholder={t('playground.apiKeyPlaceholder')}
            />
          </Col>
          <Col xs={24} md={8}>
            <Typography.Text type="secondary" style={{ display: 'block', marginBottom: 4 }}>
              {t('playground.systemPromptLabel')}
            </Typography.Text>
            <Input
              disabled={streaming || video} value={video ? '' : systemPrompt}
              onChange={(e) => setSystemPrompt(e.target.value)}
              placeholder={t('playground.systemPromptPlaceholder')}
            />
          </Col>
        </Row>
        <Space wrap style={{ marginTop: 16 }}>
          <Segmented style={{ maxWidth: '100%', overflowX: 'auto' }} disabled={streaming} value={protocol} options={available} onChange={p => { reset(); setProto(String(p)); }} />
          {(!!modes.length || !!local) && <Select style={{ width: 196 }} disabled={streaming} value={local}
            onChange={v => { reset(); setLocal(v); }}
            options={[{ value: '', label: t('probe.normal') }, ...modes.map(f => ({ value: f, label: t('adminExt.cap_' + f) }))]} />}
          {!video && <InputNumber min={1} precision={0} disabled={streaming} style={{ width: 165 }} value={limit ?? null}
            placeholder={t('portal.limit')} onChange={v => setLimit(v || undefined)} />}
          {!local && !file && (fixed.length > 0 || special.length > 0) && <Select allowClear disabled={streaming} style={{ width: 190 }}
            placeholder={t('portal.effort')} value={selected} onChange={setEffort}
            options={[
              ...(fixed.length ? [{ label: t('portal.effort'), options: choices.map(c => ({
                value: c.value, label: c.value + ' · ' + (c.verified ? t('effortCheck.verified') : c.mixed ? t('reason.manual') + ' / ' + t('effortCheck.declared') : t(c.manual ? 'reason.manual' : 'effortCheck.declared')),
              })) }] : []),
              ...(special.length ? [{ label: t('reason.modes'), options: special }] : []),
            ]} />}
          <input hidden type="file" ref={picker} accept={types.join(',')} onChange={e => {
            const f = e.target.files?.[0];
            e.target.value = '';
            if (!f) return;
            if (!types.includes(f.type) || !f.size || f.size > (local === 'local_frames' ? 12 : f.type === 'video/mp4' ? 32 : 10) * 1024 * 1024)
              return void message.warning(t(local ? 'probe.frames' : 'portal.fileLimit'));
            setEffort(undefined);
            setFile(f);
          }} />
          {!!types.length && <Button icon={<PaperClipOutlined />} disabled={streaming || !current} onClick={() => picker.current?.click()}>{t('portal.attach')}</Button>}
          {file && <Tag closable={!streaming} onClose={() => setFile(undefined)} style={{ whiteSpace: 'normal', overflowWrap: 'anywhere' }}>{file.name}</Tag>}
        </Space>
        <Typography.Paragraph type="secondary" style={{ fontSize: 12, margin: '10px 0 0' }}>
          {local ? t(local === 'local_frames' ? 'probe.frames' : 'probe.historyHint') : t(native ? 'catalog.hint' : 'portal.playHint')}{!local && types.length > 0 && ' ' + types.map(v => v.split('/')[1]).join(', ')}
        </Typography.Paragraph>
        {!!automatic.length && <div style={{ fontSize: 12, marginTop: 6, overflowWrap: 'anywhere' }}>
          {t('reason.automatic')} · {automatic.map(f => t('adminExt.cap_' + f)).join(' / ')}
        </div>}
        {persistent && !responses && !file && (
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>{t('reason.switchResponses')}</Typography.Text>
        )}
        {(selected === 'ultra' || selected === 'persistent') &&
          <Alert type="info" showIcon message={t(selected === 'ultra' ? 'reason.ultraHint' : 'reason.persistentHint')} />}
        {file && !local && <Alert showIcon type="info" message={t('portal.attachmentHint') + (video ? ' ' + t('portal.videoGuide') : '')} />}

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
              if (!e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                void sendMessage();
              }
            }}
            placeholder={t('playground.inputPlaceholder')}
          />
        </Space.Compact>
        <div style={{ display: 'flex', justifyContent: 'space-between', marginTop: 10 }}>
          <Button icon={<ClearOutlined />} onClick={() => { setPrevious(undefined); setMessages([]); setFile(undefined); }} disabled={streaming || (!messages.length && !file)}>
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

    </div>
  );
}
