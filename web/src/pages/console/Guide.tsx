import { useMemo, useState } from 'react';
import { Alert, App, Button, Card, Select, Space, Steps, Tabs, Typography } from 'antd';
import { CopyOutlined } from '@ant-design/icons';
import { useTranslation } from 'react-i18next';
import { useUserModels } from './models/useUserModels';
import { PageHeader, SectionTitle } from '@/components';
import type { UserModel } from '@/types';
import { useSearchParams } from 'react-router-dom';
import { effortChoices, hasCodexPersistent } from './models/reasoning';
import { responseExamples } from './models/responseExamples';
import { apiRoot } from './models/ApiDocModal';

function nativeExample(root: string, model: UserModel | undefined, protocol: string) {
  const levels = effortChoices(model, protocol).map(c => c.value);
  if (!model || !levels?.length) return [];
  const effort = levels.includes('medium') ? 'medium' : levels[0];
  const gemini = protocol === 'gemini-generate';
  const path = gemini ? '/v1beta/models/' + encodeURIComponent(model.name) + ':generateContent' : '/v1/messages';
  const body = gemini ? {
    contents: [{ role: 'user', parts: [{ text: 'Hello' }] }],
    generationConfig: { thinkingConfig: { thinkingLevel: effort.toUpperCase() } },
  } : {
    model: model.name, max_tokens: 1024, messages: [{ role: 'user', content: 'Hello' }], output_config: { effort },
  };
  return [{ title: 'Python · ' + levels.join(' / '), code: [
    'import requests', 'r = requests.post(' + JSON.stringify(root + path) + ',',
    '    headers={"Authorization": "Bearer ' + KEY + '"},', '    json=' + JSON.stringify(body) + ')',
    'r.raise_for_status()', 'print(r.json())',
  ].join('\n') }];
}

type ClientKey = 'responses' | 'embedding' | 'claude-code' | 'codex' | 'opencode' | 'gemini-cli' | 'cline' | 'sdk' | 'images' | 'custom';

const KEY = '<YOUR_API_KEY>';

/** Per-client, copy-ready configuration for reaching this gateway. The key is never shown
 * (only its creation dialog reveals it); the user pastes it into the placeholder. */
export default function Guide() {
  const { t } = useTranslation(['console', 'common']);
  const { message } = App.useApp();
  const [params] = useSearchParams();
  const requested = params.get('model') ?? '';
  const models = useUserModels();
  const root = apiRoot(models.data?.base_url ?? '');
  const textModels = useMemo(() => (models.data?.models ?? []).filter((m) => m.type === 'text').map((m) => m.name), [models.data]);
  const imageModels = useMemo(() => (models.data?.models ?? []).filter((m) => m.type === 'image' && m.kind === 'model').map((m) => m.name), [models.data]);
  const imageModel = imageModels.includes(requested) ? requested : imageModels[0] ?? 'gpt-image-2.5';
  const embeddings = (models.data?.models ?? []).filter(m => m.type === 'embedding');
  const embedding = embeddings.find(m => m.name === requested)?.name ?? embeddings[0]?.name ?? 'text-embedding-3-small';
  const customModels = useMemo(
    () => (models.data?.models ?? []).filter((m) => m.type === 'custom' && m.kind === 'model' && (m.endpoints?.length ?? 0) + (m.async_endpoints?.length ?? 0) > 0),
    [models.data],
  );
  const [model, setModel] = useState<string>('');
  const chosen = model || (textModels.includes(requested) ? requested : textModels[0]) || 'gpt-5.5';
  const selected = models.data?.models.find(m => m.name === chosen && m.type === 'text');
  const initial = params.get('tab') || '';
  const [tab, setTab] = useState<ClientKey>(['responses','images','custom','embedding','sdk','gemini-cli','codex','opencode','cline'].includes(initial) ? initial as ClientKey : 'claude-code');

  const copy = (text: string) =>
    void import('@/utils/clipboard')
      .then(({ copyText }) => copyText(text))
      .then((ok) => {
        if (ok) message.success(t('common:action.copied'));
      });

  const chatEffort = effortChoices(selected, 'openai-completions')[0]?.value;
  const snippets: Record<ClientKey, { steps: string[]; blocks: { title: string; code: string }[] }> = useMemo(
    () => ({
      responses: responseExamples(root, selected, key => t('common:portal.' + key)),
      embedding: { steps: [t('common:portal.step1')], blocks: [{ title: 'Python · Embeddings', code: [
        'import os, requests',
        'r = requests.post(' + JSON.stringify(root + '/v1/embeddings') + ',',
        '    headers={"Authorization":"Bearer " + os.environ["YZAPI_API_KEY"]},',
        '    json={"model":' + JSON.stringify(embedding) + ',"input":"Hello"})',
        'r.raise_for_status()', 'print(r.json())',
      ].join('\n') }] },
      'claude-code': {
        steps: [t('console:guide.claudeCode.s1'), t('console:guide.claudeCode.s2'), t('console:guide.claudeCode.s3')],
        blocks: [
          ...nativeExample(root, selected, 'anthropic-messages'),
          {
            title: '~/.claude/settings.json',
            code: JSON.stringify(
              { env: { ANTHROPIC_BASE_URL: root, ANTHROPIC_AUTH_TOKEN: KEY, ANTHROPIC_MODEL: chosen, ANTHROPIC_DEFAULT_SONNET_MODEL: chosen, ANTHROPIC_DEFAULT_OPUS_MODEL: chosen } },
              null,
              2,
            ),
          },
          {
            title: t('console:guide.orShell'),
            code: [`export ANTHROPIC_BASE_URL="${root}"`, `export ANTHROPIC_AUTH_TOKEN="${KEY}"`, `export ANTHROPIC_MODEL="${chosen}"`, `claude`].join('\n'),
          },
        ],
      },
      codex: {
        steps: [t('console:guide.codex.s1'), t('console:guide.codex.s2'), t('console:guide.codex.s3'),
          ...(selected?.kind === 'model' && selected.profiles?.some(hasCodexPersistent) ? [t('common:reason.codexStep')] : [])],
        blocks: [
          {
            title: '~/.codex/config.toml',
            code: [
              `model_provider = "yzapi"`,
              `model = "${chosen}"`,
              ``,
              `[model_providers.yzapi]`,
              `name = "yzapi"`,
              `base_url = "${root}/v1"`,
              `env_key = "YZAPI_API_KEY"`,
              `wire_api = "responses"`,
            ].join('\n'),
          },
          { title: t('console:guide.orShell'), code: [`export YZAPI_API_KEY="${KEY}"`, `codex`].join('\n') },
        ],
      },
      opencode: {
        steps: [t('console:guide.opencode.s1'), t('console:guide.opencode.s2'), t('console:guide.opencode.s3'), t('console:guide.opencode.s4')],
        blocks: [
          {
            title: '~/.config/opencode/opencode.json',
            code: JSON.stringify(
              {
                $schema: 'https://opencode.ai/config.json',
                provider: {
                  yzapi: {
                    npm: '@ai-sdk/openai-compatible',
                    name: 'yzapi',
                    options: { baseURL: `${root}/v1`, apiKey: '{env:YZAPI_API_KEY}' },
                    models: { [chosen]: { name: chosen } },
                  },
                },
                model: `yzapi/${chosen}`,
              },
              null,
              2,
            ),
          },
          { title: t('console:guide.orShell'), code: [`export YZAPI_API_KEY="${KEY}"`, `opencode`].join('\n') },
        ],
      },
      'gemini-cli': {
        steps: [t('console:guide.geminiCli.s1'), t('console:guide.geminiCli.s2'), t('console:guide.geminiCli.s3'), t('console:guide.geminiCli.s4')],
        blocks: [
          ...nativeExample(root, selected, 'gemini-generate'),
          {
            title: t('console:guide.orShell'),
            code: [`export GEMINI_API_KEY="${KEY}"`, `export GOOGLE_GEMINI_BASE_URL="${root}"`, `gemini -m "${chosen}"`].join('\n'),
          },
        ],
      },
      cline: {
        steps: [t('console:guide.cline.s1'), t('console:guide.cline.s2'), t('console:guide.cline.s3')],
        blocks: [
          {
            title: t('console:guide.cline.fields'),
            code: [`API Provider: OpenAI Compatible`, `Base URL: ${root}/v1`, `API Key: ${KEY}`, `Model ID: ${chosen}`].join('\n'),
          },
          {
            title: t('console:guide.cline.anthropic'),
            code: [`API Provider: Anthropic`, `Base URL: ${root}`, `API Key: ${KEY}`, `Model: ${chosen}`].join('\n'),
          },
        ],
      },
      sdk: {
        steps: [t('console:guide.sdk.s1'), t('console:guide.sdk.s2')],
        blocks: [
          {
            title: 'curl (Chat Completions)',
            code: [
              `curl ${root}/v1/chat/completions \\`,
              `  -H "Authorization: Bearer ${KEY}" -H "Content-Type: application/json" \\`,
              `  -d '${JSON.stringify({ model: chosen, messages: [{ role: 'user', content: 'Hello' }], reasoning_effort: chatEffort }).replace(/'/g, "'\\''")}'`,
            ].join('\n'),
          },
          {
            title: 'Python (openai)',
            code: [`from openai import OpenAI`, `client = OpenAI(base_url="${root}/v1", api_key="${KEY}")`, `r = client.chat.completions.create(model="${chosen}", messages=[{"role": "user", "content": "Hello"}])`, `print(r.choices[0].message.content)`].join('\n'),
          },
          {
            title: 'Python (anthropic)',
            code: [`import anthropic`, `client = anthropic.Anthropic(base_url="${root}", api_key="${KEY}")`, `m = client.messages.create(model="${chosen}", max_tokens=256, messages=[{"role": "user", "content": "Hello"}])`, `print(m.content[0].text)`].join('\n'),
          },
        ],
      },
      images: {
        // One image model serves generation, editing and variations; the paths differ.
        steps: [t('console:guide.images.s1'), t('console:guide.images.s2'), t('console:guide.images.s3')],
        blocks: [
          { title: t('console:guide.images.available'), code: imageModels.length ? imageModels.map((m) => `${m}  ->  POST ${root}/v1/images/generations | /images/edits | /images/variations`).join('\n') : t('console:guide.images.none') },
          {
            title: t('console:guide.images.generate'),
            code: [
              `curl ${root}/v1/images/generations \\`,
              `  -H "Authorization: Bearer ${KEY}" -H "Content-Type: application/json" \\`,
              `  -d '{"model":"${imageModel}","prompt":"a cat by a rainy window","size":"1024x1024","n":1}'`,
            ].join('\n'),
          },
          {
            title: t('console:guide.images.edit'),
            code: [
              `curl ${root}/v1/images/edits \\`,
              `  -H "Authorization: Bearer ${KEY}" \\`,
              `  -F model=${imageModel} -F prompt="make it night" \\`,
              `  -F "image[]=@a.png;type=image/png" -F "image[]=@b.png;type=image/png" \\`,
              `  -F "mask=@mask.png;type=image/png"`,
            ].join('\n'),
          },
          {
            title: t('console:guide.images.variation'),
            code: [`curl ${root}/v1/images/variations \\`, `  -H "Authorization: Bearer ${KEY}" \\`, `  -F model=${imageModel} -F "image=@a.png;type=image/png" -F n=2`].join('\n'),
          },
          {
            title: 'Python (openai)',
            code: [
              `from openai import OpenAI`,
              `client = OpenAI(base_url="${root}/v1", api_key="${KEY}")`,
              `img = client.images.generate(model="${imageModel}", prompt="a cat by a rainy window", size="1024x1024")`,
              `edit = client.images.edit(model="${imageModel}", image=[open("a.png", "rb"), open("b.png", "rb")], prompt="make it night")`,
              `var = client.images.create_variation(model="${imageModel}", image=open("a.png", "rb"))`,
              `print(img.data[0].url or img.data[0].b64_json[:20])`,
            ].join('\n'),
          },
        ],
      },
      custom: (() => {
        // Non-chat JSON models (TypeSafe Jev, rerankers, classifiers): each is called on the
        // path(s) its account declares, with the same key as everything else.
        const syncModels = customModels.filter((m) => m.endpoints?.length);
        const asyncModels = customModels.filter((m) => m.async_endpoints?.length);
        // The TypeSafe sample is shown when the user has a synchronous custom model, or has
        // no custom model at all (as a generic illustration); never to async-only users.
        const showSync = syncModels.length > 0 || asyncModels.length === 0;
        const first = syncModels[0];
        const cm = first?.name ?? 'jev';
        const cp = first?.endpoints?.[0] ?? '/systemone';
        const list = customModels.length
          ? customModels
              .map((m) =>
                [
                  ...(m.endpoints ?? []).map((p) => `POST ${root}/v1${p}`),
                  ...(m.async_endpoints ?? []).map((p) => `POST ${root}/v1${p}  ->  GET|DELETE ${root}/v1${p}/{id}`),
                ]
                  .map((x, i) => (i === 0 ? `${m.name}  ->  ${x}` : `${' '.repeat(m.name.length)}  ->  ${x}`))
                  .join('\n'),
              )
              .join('\n')
          : t('console:guide.custom.none');
        // Asynchronous task APIs (3D / video generation): create, poll until a terminal
        // status, then download; the gateway charges once at the terminal answer. One
        // example per request format the server recognised (task_kind is judged from the
        // upstream model, not the request name); a generic one when none is known.
        const asyncExample = (m: UserModel) => {
          const ap = m.async_endpoints?.[0] ?? '/contents/generations/tasks';
          let body: string;
          let title: string;
          let result: string;
          if (m.task_kind === '3d') {
            title = t('console:guide.custom.async3dTitle');
            body = `{"model":"${m.name}","geometry_quality":"low","content":[{"type":"image_url","image_url":{"url":"https://example.com/input.png"}}]}`;
            result = t('console:guide.custom.asyncResult3d');
          } else if (m.task_kind === 'video') {
            title = t('console:guide.custom.asyncVideoTitle');
            body = `{"model":"${m.name}","content":[{"type":"text","text":"${t('console:guide.custom.videoPrompt')}"}],"resolution":"480p","duration":5,"ratio":"16:9"}`;
            result = t('console:guide.custom.asyncResultVideo');
          } else {
            title = t('console:guide.custom.asyncTitle');
            body = `{"model":"${m.name}"}`;
            result = t('console:guide.custom.asyncResultGeneric');
          }
          return {
            title: `${title} · ${m.name}`,
            code: [
              `# ${t('console:guide.custom.asyncCreate')}`,
              ...(m.task_kind ? [] : [`# ${t('console:guide.custom.asyncGenericHint')}`]),
              `curl ${root}/v1${ap} \\`,
              `  -H "Authorization: Bearer ${KEY}" -H "Content-Type: application/json" \\`,
              `  -d '${body}'`,
              `# ${t('console:guide.custom.asyncPoll')}`,
              `# ${result}`,
              `curl ${root}/v1${ap}/<task_id> -H "Authorization: Bearer ${KEY}"`,
              `# ${t('console:guide.custom.asyncCancel')}`,
              `curl -X DELETE ${root}/v1${ap}/<task_id> -H "Authorization: Bearer ${KEY}"`,
            ].join('\n'),
          };
        };
        const exampleModels = [
          asyncModels.find((m) => m.task_kind === '3d'),
          asyncModels.find((m) => m.task_kind === 'video'),
        ].filter((m): m is UserModel => !!m);
        if (!exampleModels.length && asyncModels.length) exampleModels.push(asyncModels[0]);
        const asyncBlocks = exampleModels.map(asyncExample);
        const syncBlocks = showSync
          ? [
              {
                title: 'curl',
                code: [
                  `curl ${root}/v1${cp} \\`,
                  `  -H "Authorization: Bearer ${KEY}" -H "Content-Type: application/json" \\`,
                  `  -d '{"model":"${cm}","state":"I was charged twice.","questions":{"billing":{"type":"noul","instructions":"Is this about billing?"}}}'`,
                ].join('\n'),
              },
              {
                title: 'Python (typesafe_sdk, TypeSafe Jev)',
                code: [
                  `# pip install typesafe-sdk   (or: export TYPESAFE_BASE_URL="${root}" TYPESAFE_API_KEY="${KEY}")`,
                  `from typesafe_sdk import TypeSafeClient, Noul`,
                  `with TypeSafeClient(base_url="${root}", api_key="${KEY}") as client:`,
                  `    r = client.system_one(state="I was charged twice.", questions={"billing": Noul(instructions="Is this about billing?")})`,
                  `    print(r.answers["billing"])`,
                ].join('\n'),
              },
              {
                title: 'Python (requests)',
                code: [
                  `import requests`,
                  `r = requests.post("${root}/v1${cp}", headers={"Authorization": "Bearer ${KEY}"},`,
                  `                  json={"model": "${cm}", "state": "I was charged twice.", "questions": {"billing": {"type": "noul", "instructions": "Is this about billing?"}}})`,
                  `print(r.status_code, r.json())`,
                ].join('\n'),
              },
            ]
          : [];
        return {
          steps: [
            ...(showSync ? [t('console:guide.custom.s1'), t('console:guide.custom.s2')] : []),
            ...(asyncModels.length ? [t('console:guide.custom.asyncS1'), t('console:guide.custom.asyncS2')] : []),
            t('console:guide.custom.s3'),
          ],
          blocks: [{ title: t('console:guide.custom.available'), code: list }, ...asyncBlocks, ...syncBlocks],
        };
      })(),
    }),
    [root, chosen, selected, embedding, customModels, imageModels, imageModel, t],
  );

  const current = snippets[tab];
  const items = (['claude-code', 'codex', 'opencode', 'gemini-cli', 'cline', 'sdk', 'responses', 'embedding', 'images', 'custom'] as ClientKey[]).map((k) => ({ key: k, label: t(`console:guide.tabs.${k}`) }));

  return (
    <div>
      <PageHeader title={t('console:guide.title')} subtitle={t('console:guide.subtitle')} />
      <Card className="yz-card" style={{ marginBottom: 16 }}>
        <Space wrap size={16}>
          <span>
            <Typography.Text type="secondary">{t('console:models.baseUrl')}：</Typography.Text>
            <Typography.Text className="yz-mono" copyable={{ text: root }}>
              {root || '-'}
            </Typography.Text>
          </span>
          {!['images','custom','embedding'].includes(tab) && <span>
            <Typography.Text type="secondary">{t('console:guide.model')}：</Typography.Text>
            <Select size="small" showSearch style={{ minWidth: 220 }} value={chosen} onChange={setModel} options={textModels.map((m) => ({ value: m, label: m }))} loading={models.isLoading} />
          </span>}
        </Space>
        <Alert type="info" showIcon style={{ marginTop: 12 }} message={t('console:guide.keyHint')} />
      </Card>

      <Card className="yz-card">
        <Tabs activeKey={tab} onChange={(k) => setTab(k as ClientKey)} items={items} />
        <Steps size="small" direction="vertical" current={-1} items={current.steps.map((s) => ({ title: s }))} style={{ marginBottom: 16 }} />
        {current.blocks.map((b) => (
          <div key={b.title} style={{ marginBottom: 16 }}>
            <SectionTitle
              extra={
                <Button size="small" icon={<CopyOutlined />} onClick={() => copy(b.code)}>
                  {t('common:action.copy')}
                </Button>
              }
            >
              {b.title}
            </SectionTitle>
            <pre className="yz-code-block" style={{ margin: 0 }}>{b.code}</pre>
          </div>
        ))}
        <Typography.Paragraph type="secondary" style={{ fontSize: 12, marginTop: 8 }}>
          {t('console:guide.protocolNote')}
        </Typography.Paragraph>
      </Card>
    </div>
  );
}
