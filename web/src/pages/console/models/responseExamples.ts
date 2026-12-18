import { effortChoices, hasCodexPersistent } from './reasoning';
import type { UserModel } from '@/types';

export function responseExamples(root: string, model: UserModel | undefined, label: (key: string) => string) {
  if (!model || (model.protocols && !model.protocols.includes('openai-responses'))) {
    return { steps: [label('noProtocol')], blocks: [] };
  }
  const supports = (key: string) => model.profiles?.some(p => p.features.includes(key));
  const setup = [
    'import os, requests',
    'base = ' + JSON.stringify(root + '/v1'),
    'model = ' + JSON.stringify(model.name),
    'headers = {"Authorization": "Bearer " + os.environ["YZAPI_API_KEY"]}',
  ];
  const post = (body: string, endpoint = '/responses') => [
    'body = {"model": model, ' + body + '}',
    'r = requests.post(base + "' + endpoint + '", headers=headers, json=body)',
    'r.raise_for_status()',
    'print(r.json())',
  ];
  const blocks = [{ title: 'Python · Responses', code: [...setup, ...post('"input": "Hello"')].join('\n') }];
  const routes = model.profiles?.filter(p => !p.chat_only);
  const choices = effortChoices(model, 'openai-responses');
  const effort = routes?.find(p => choices.some(c => c.value === p.default))?.default ?? choices[0]?.value;
  if (effort) blocks.push({ title: 'Python · ' + label('effort'), code: [
    ...setup, ...post('"input": "Review this design", "reasoning": {"effort": ' + JSON.stringify(effort) + '}'),
  ].join('\n') });
  if (routes?.some(p => p.ultra_effort)) blocks.push({ title: 'Python · Ultra', code: [
    ...setup, ...post('"input": "Review this design", "reasoning": {"effort": "ultra"}'),
  ].join('\n') });
  if (supports('websocket')) blocks.push({ title: 'Python · WebSocket (websocket-client)', code: [
    'import json, os, websocket',
    'ws = websocket.create_connection(' + JSON.stringify(root.replace(/^http/, 'ws') + '/v1/responses') + ',',
    '    header={"Authorization": "Bearer " + os.environ["YZAPI_API_KEY"]}, suppress_origin=True)',
    'ws.send(json.dumps({"type":"response.create", "model":' + JSON.stringify(model.name) + ', "input":"Hello"}))',
    'while True:',
    '    event = json.loads(ws.recv())',
    '    print(event)',
    '    if event["type"] in ("response.completed","response.failed","response.incomplete","response.cancelled","response.canceled","error"): break',
    'ws.close()',
  ].join('\n') });
  for (const video of [false, true]) {
    if (!supports(video ? 'server_video' : 'files')) continue;
    const file = video ? 'clip.mp4' : 'report.pdf';
    const content = video ? '{"type":"input_video_reference", "execution":"server", "file_id":fid}' : '{"type":"input_file", "file_id":fid}';
    const tools = video ? '"tools":[{"type":"video_read","execution":"server"}], ' : '';
    blocks.push({ title: label(video ? 'videoGuide' : 'fileGuide'), code: [
      ...setup, 'from urllib.parse import quote',
      'with open("' + file + '", "rb") as f:',
      '    upload = requests.post(base + "/files", headers={**headers, "X-YZ-Model": model},',
      '        data={"purpose":"user_data"}, files={"file":f})',
      'upload.raise_for_status()',
      'fid = upload.json()["id"]',
      'try:',
      ...post(tools + '"input":[{"role":"user","content":[' + content + ', {"type":"input_text","text":"Summarize"}]}]').map(x => '    ' + x),
      'finally:',
      '    requests.delete(base + "/files/" + quote(fid, safe=""), headers=headers).raise_for_status()',
    ].join('\n') });
  }
  if (routes?.some(hasCodexPersistent)) blocks.push({ title: 'Codex Persistent', code: [
    '# ' + label('codexPersistentGuide'),
    ...setup, ...post('"input":"Review this design", "reasoning":{"effort":"persistent"}'),
  ].join('\n') });
  if (supports('audio')) blocks.push({ title: 'Python · input_audio', code: [
    ...setup, 'import base64',
    'with open("clip.wav", "rb") as f:',
    '    audio = "data:audio/wav;base64," + base64.b64encode(f.read()).decode("ascii")',
    ...post('"input":[{"role":"user","content":[{"type":"input_audio","audio_url":audio},' +
      '{"type":"input_text","text":"Transcribe this recording."}]}]'),
  ].join('\n') });
  if (supports('video')) blocks.push({ title: label('clientRead'), code: [
    ...setup, '# ' + label('clientFrames'),
    ...post('"tools":[{"type":"video_read","execution":"client"}], ' +
      '"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"clip_1"},' +
      '{"type":"input_text","text":"Request frames from the first second."}]}]'),
  ].join('\n') });
  if (supports('compact')) blocks.push({ title: 'Python · /responses/compact', code: [
    ...setup, ...post('"input":[{"role":"user","content":"Pick a color."},' +
      '{"role":"assistant","content":"Blue."}]', '/responses/compact'),
  ].join('\n') });
  if (supports('cache')) blocks.push({ title: 'Python · prompt_cache_options', code: [
    ...setup, ...post('"prompt_cache_options":{"ttl":"30m"}, "input":"Summarize this document: ..."'),
  ].join('\n') });
  if (supports('storage')) blocks.push({ title: 'Python · previous_response_id', code: [
    ...setup, 'from urllib.parse import quote',
    ...post('"store":True, "input":"Remember the color blue."'),
    'rid = r.json()["id"]',
    'try:',
    ...post('"previous_response_id":rid, "store":False, "input":"What color did I mention?"').map(line => '    ' + line),
    'finally:',
    '    requests.delete(base + "/responses/" + quote(rid, safe=""), headers=headers).raise_for_status()',
  ].join('\n') });
  if (supports('background')) {
    const extra = model.persistent ? ', "tools":[{"type":"clock"}], "reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}, "max_output_tokens":' + Math.min(4096,model.persistent_max_tokens || 4096) : '';
    blocks.push({ title: label(model.persistent ? 'persistent' : 'background'), code: [
      ...setup, ...post('"background":True, "input":"Review this design"' + extra),
      'from urllib.parse import quote',
      'url = base + "/responses/" + quote(r.json()["id"], safe="")',
      'print(requests.get(url, headers=headers).json())',
      '# requests.post(url + "/cancel", headers=headers).raise_for_status()',
    ].join('\n') });
  }
  return { steps: [label('step1'), label('step2'), label('featureHint')], blocks };
}
