import type { ModelProfile } from '@/types';

// Only the user catalog's authorized Responses feature enables the UI.
// The model-level persistent flag belongs to background reasoning.
export function hasCodexPersistent(profile: ModelProfile) {
  return !profile.chat_only && profile.features.includes('codex_persistent');
}
