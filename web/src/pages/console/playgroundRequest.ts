import type { UserModel } from '@/types';

export interface ChatMsg {
  role: 'user' | 'assistant';
  content: string;
  transient?: boolean;
  ttftMs?: number;
  totalMs?: number;
}

export function attachmentTypes(model: UserModel | undefined, responses: boolean) {
  const supports = (key: string) => responses && model?.profiles?.some(p => p.features.includes(key));
  const types = ['image/jpeg', 'image/png', 'image/webp'];
  if (supports('files')) types.push('text/plain', 'application/pdf');
  if (supports('audio')) types.push('audio/mpeg', 'audio/wav', 'audio/x-wav');
  if (supports('server_video')) types.push('video/mp4');
  return types;
}

function dataUrl(file: File) {
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result));
    reader.onerror = () => reject(reader.error);
    reader.readAsDataURL(file);
  });
}

interface Reply {
  type?: string;
  status?: string;
  delta?: string;
  error?: { message?: string };
  response?: Reply;
  output?: { content?: { text?: string; refusal?: string }[] }[];
  choices?: { finish_reason?: string; delta?: { content?: string; reasoning_content?: string }; message?: { content?: string } }[];
}

async function readReply(resp: Response, emit: (text: string) => void, interrupted: string) {
  let received = false;
  let terminal = false;
  let finished = false;
  const accept = (ev: Reply) => {
    const reply = ev.response || ev;
    if (reply.error || ev.type === 'error' || ['failed','cancelled','canceled'].includes(reply.status || '') ||
      ['response.failed','response.canceled','response.cancelled'].includes(ev.type || '')) throw new Error(interrupted);
    const choice = ev.choices?.[0];
    if (choice?.finish_reason) finished = true;
    const text = ev.type === 'response.output_text.delta' || ev.type === 'response.refusal.delta' ? ev.delta :
      choice?.delta?.content || choice?.delta?.reasoning_content || choice?.message?.content;
    if (text) { received = true; emit(text); }
    if (!received && (!ev.type || ev.type === 'response.completed' || ev.type === 'response.incomplete')) {
      const whole = reply.output?.flatMap(o => o.content || []).map(c => c.text || c.refusal || '').join('');
      if (whole) { received = true; emit(whole); }
    }
    if (ev.type === 'response.incomplete' || reply.status === 'incomplete') throw new Error(interrupted);
    if (ev.type === 'response.completed') terminal = true;
  };
  if (resp.headers.get('Content-Type')?.toLowerCase().includes('application/json')) {
    accept(await resp.json());
    return;
  }
  if (!resp.body) throw new Error(interrupted);
  const reader = resp.body.getReader();
  const decoder = new TextDecoder();
  let buf = '';
  try {
    while (!terminal) {
      const { done, value } = await reader.read();
      buf += decoder.decode(value, { stream: !done });
      const lines = buf.split('\n');
      buf = done ? '' : lines.pop() ?? '';
      for (const line of lines) {
        if (!line.startsWith('data:')) continue;
        const data = line.slice(5).trim();
        if (!data) continue;
        if (data === '[DONE]') { terminal = true; break; }
        accept(JSON.parse(data));
      }
      if (done) break;
    }
  } finally {
    await reader.cancel().catch(() => {});
  }
  if (!terminal && !finished) throw new Error(interrupted);
}

export function removeTurn(base: string, key: string, id: string) {
  return fetch(base.replace(/\/+$/, '') + '/responses/' + encodeURIComponent(id), {
    method: 'DELETE', headers: { Authorization: 'Bearer ' + key.trim() },
    redirect: 'error', credentials: 'omit', signal: AbortSignal.timeout(10000),
  }).then(r => r.ok).catch(() => false);
}

interface RequestOptions {
  local?: string; previous?: string; resume?: (id?: string, atLimit?: boolean) => void;
  native?: 'anthropic-messages' | 'gemini-generate';
  baseUrl: string; key: string; model: string; responses: boolean; system: string;
  prompt: string; history: ChatMsg[]; file?: File; effort?: string; limit?: number;
  signal: AbortSignal; emit: (text: string) => void; cleanupWarning: () => void; interrupted: string;
}

class HttpFailure extends Error {
  constructor(readonly status: number, detail: string) {
    super('HTTP ' + status + detail);
  }
}

export async function play(o: RequestOptions) {
  const base = o.baseUrl.replace(/\/+$/, '');
  const headers = { Authorization: 'Bearer ' + o.key };
  const send = async (path: string, init: RequestInit) => {
    const resp = await fetch(base + path, { redirect: 'error', credentials: 'omit', ...init });
    if (!resp.ok) {
      const err = await resp.json().catch(() => null);
      // Public HTTP errors are redacted by the gateway before reaching the browser.
      const { code, type, param, message } = err?.error ?? {};
      const parts = [code || type, param, message].filter((v): v is string => typeof v === 'string' && !!v.trim());
      const detail = parts.map(v => ' · ' + v.split(o.key).join('[redacted]').slice(0, 300)).join('');
      throw new HttpFailure(resp.status, detail);
    }
    return resp;
  };
  if (o.local) {
    const frames = o.local === 'local_frames';
    if (!o.responses || (frames && o.file?.type !== 'video/mp4')) throw new Error(o.interrupted);
    const resp = await send('/responses', {
      method: 'POST', signal: o.signal, headers: { ...headers, 'Content-Type': 'application/json', 'X-YZ-Mode': o.local },
      body: JSON.stringify({ model: o.model, input: o.prompt, stream: false, instructions: o.system.trim() || undefined,
        max_output_tokens: o.limit, previous_response_id: frames ? undefined : o.previous,
        yz_video: frames && o.file ? await dataUrl(o.file) : undefined }),
    });
    if (!frames) {
      const result = await resp.json();
      const id = typeof result.id === 'string' && /^resp_yzlocal_[a-zA-Z0-9_-]+$/.test(result.id) ? result.id : undefined;
      const mode = resp.headers.get('X-YZ-Continuation');
      o.resume?.(mode?.startsWith('local;') ? id : undefined, mode === 'limit');
      await readReply(Response.json(result), o.emit, o.interrupted);
    } else await readReply(resp, o.emit, o.interrupted);
    return;
  }
  if (o.native) {
    const gemini = o.native === 'gemini-generate';
    const turns = o.history.filter(m => !m.transient).map(({ role, content }) => ({ role, content }));
    turns.push({ role: 'user', content: o.prompt });
    const system = o.system.trim();
    const body = gemini ? {
      contents: turns.map(m => ({ role: m.role === 'assistant' ? 'model' : 'user', parts: [{ text: m.content }] })),
      systemInstruction: system ? { parts: [{ text: system }] } : undefined,
      generationConfig: { maxOutputTokens: o.limit, thinkingConfig: o.effort ? { thinkingLevel: o.effort.toUpperCase() } : undefined },
    } : {
      model: o.model, messages: turns, system: system || undefined, max_tokens: o.limit ?? 1024,
      output_config: o.effort ? { effort: o.effort } : undefined,
    };
    const path = gemini ? '/models/' + encodeURIComponent(o.model) + ':generateContent' : '/messages';
    const result = await (await send(path, {
      method: 'POST', body: JSON.stringify(body), headers: { ...headers, 'Content-Type': 'application/json' }, signal: o.signal,
    })).json();
    const parts = gemini ? result.candidates?.[0]?.content?.parts : result.content;
    for (const part of parts ?? []) {
      if ((gemini ? !part.thought : part.type === 'text') && typeof part.text === 'string') o.emit(part.text);
    }
    return;
  }
  const file = o.file;
  const video = file?.type === 'video/mp4';
  const payload: Record<string, unknown> = { model: o.model, stream: !video };
  const turns: { role: string; content: unknown }[] = [];
  if (!video && o.system.trim()) turns.push({ role: 'system', content: o.system.trim() });
  if (!file) {
    for (const m of o.history) if (!m.transient) turns.push({ role: m.role, content: m.content });
  }
  let id = '';
  try {
    let part;
    if (file) {
      if (file.type.startsWith('image/')) {
        const url = await dataUrl(file);
        part = o.responses ? { type: 'input_image', image_url: url } : { type: 'image_url', image_url: { url } };
      } else if (file.type.startsWith('audio/')) {
        part = { type: 'input_audio', audio_url: await dataUrl(file) };
      } else {
        const form = new FormData();
        form.append('purpose', 'user_data');
        form.append('file', file);
        // Finish an upload even on Stop so the returned id can be cleaned up.
        try {
          const upload = await send('/files', { method: 'POST', body: form, headers: { ...headers, 'X-YZ-Model': o.model }, signal: AbortSignal.timeout(120000) });
          const result = await upload.json();
          if (typeof result.id !== 'string' || result.id === '.' || result.id.includes('..') || !/^[A-Za-z0-9._:@-]+$/.test(result.id)) throw new Error(o.interrupted);
          id = result.id;
        } catch (err) {
          // A client rejection did not create a file. A lost response or a
          // server/storage failure may leave one behind without a usable ID.
          if (!(err instanceof HttpFailure) || err.status >= 500 || err.status === 408) o.cleanupWarning();
          throw err;
        }
        part = video ? { type: 'input_video_reference', execution: 'server', file_id: id } : { type: 'input_file', file_id: id };
        if (video) payload.tools = [{ type: 'video_read', execution: 'server' }];
      }
    }
    turns.push({ role: 'user', content: part ? [part, { type: o.responses ? 'input_text' : 'text', text: o.prompt }] : o.prompt });
    payload[o.responses ? 'input' : 'messages'] = turns;
    if (!video && o.limit) payload[o.responses ? 'max_output_tokens' : 'max_tokens'] = o.limit;
    if (!file && o.effort) {
      if (o.responses) payload.reasoning = { effort: o.effort };
      else payload.reasoning_effort = o.effort;
    }
    o.signal.throwIfAborted();
    const resp = await send(o.responses ? '/responses' : '/chat/completions', {
      method: 'POST', signal: o.signal, headers: { ...headers, 'Content-Type': 'application/json' }, body: JSON.stringify(payload),
    });
    await readReply(resp, o.emit, o.interrupted);
  } finally {
    if (id) {
      try {
        await send('/files/' + encodeURIComponent(id), { method: 'DELETE', headers, signal: AbortSignal.timeout(15000) });
      } catch { o.cleanupWarning(); }
    }
  }
}
