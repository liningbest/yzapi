import { create } from 'zustand';
import { authApi } from '@/api';

const DEFAULT_NAME = 'YZ AI Gateway';

interface SiteState {
  name: string;
  baseUrl: string;
  version: string;
  /** Base currency of cost figures (from Settings → Pricing). */
  currency: string;
  publicMode: boolean;
  allowRegistration: boolean;
  requireInviteCode: boolean;
  oauthEnabled: boolean;
  oauthProviderName: string;
  balanceEnabled: boolean;
  loaded: boolean;
  refresh: () => Promise<void>;
}

/** Public site info (site name, data-plane base URL) shared by login page, sidebar and title. */
export const useSiteStore = create<SiteState>((set) => ({
  name: DEFAULT_NAME,
  baseUrl: `${window.location.origin}/v1`,
  version: '',
  currency: 'CNY',
  publicMode: false,
  allowRegistration: false,
  requireInviteCode: false,
  oauthEnabled: false,
  oauthProviderName: '',
  balanceEnabled: false,
  loaded: false,
  refresh: async () => {
    try {
      const info = await authApi.publicInfo();
      set({
        name: info.site_name?.trim() || DEFAULT_NAME,
        baseUrl: info.base_url || `${window.location.origin}/v1`,
        version: info.version ?? '',
        currency: info.currency || 'CNY',
        publicMode: Boolean(info.public_mode),
        allowRegistration: Boolean(info.allow_registration),
        requireInviteCode: Boolean(info.require_invite_code),
        oauthEnabled: Boolean(info.oauth_enabled),
        oauthProviderName: info.oauth_provider_name || '',
        balanceEnabled: Boolean(info.balance_enabled),
        loaded: true,
      });
    } catch {
      set({ loaded: true });
    }
  },
}));

export const useSiteName = () => useSiteStore((s) => s.name);

// Keep the browser tab title in sync.
useSiteStore.subscribe((s) => {
  document.title = s.name;
});
void useSiteStore.getState().refresh();
