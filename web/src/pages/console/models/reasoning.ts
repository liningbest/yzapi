import type { ModelProfile, UserModel } from '@/types';

// Only the user catalog's authorized Responses feature enables the UI.
// The model-level persistent flag belongs to background reasoning.
export function hasCodexPersistent(profile: ModelProfile) {
  return !profile.chat_only && profile.features.includes('codex_persistent');
}

// Use only the selected wire protocol. Auth and key-pool intersections are
// computed server-side. Never infer a level from a generic thinking flag.
export function effortChoices(model: UserModel | undefined, proto: string) {
  const known = model?.native_profiles?.find(p => p.protocol === proto)
    ?? model?.protocol_declarations?.find(p => p.protocol === proto);
  const verified = model?.verified_efforts?.[proto] ?? [];
  const routes = (model?.profiles ?? []).filter(p => proto === 'openai-responses' ? !p.chat_only :
    proto === 'openai-completions' && p.chat);
  const choices = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'].filter(v =>
    verified.includes(v) || known?.levels?.includes(v) ||
    routes.some(p => (!known?.scoped || p.manual_levels || p.mixed_levels) && p.levels?.includes(v)));
  return choices.map(value => ({
    value,
    verified: verified.includes(value),
    manual: routes.some(p => p.manual_levels && p.levels?.includes(value)),
    mixed: routes.some(p => p.mixed_levels && p.levels?.includes(value)),
  }));
}
