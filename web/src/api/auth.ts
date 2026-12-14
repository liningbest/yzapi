import { get, http, post } from './client';
import type { LoginResponse, PublicInfo, User } from '@/types';

export const authApi = {
  login: (username: string, password: string, totp_code?: string) =>
    post<LoginResponse>('/api/auth/login', { username, password, ...(totp_code ? { totp_code } : {}) }, { skipErrorToast: true }),
  register: (body: { username: string; email?: string; password: string; invite_code?: string }) =>
    post<LoginResponse>('/api/auth/register', body, { skipErrorToast: true }),
  oauthVerifyMFA: (mfa_token: string, totp_code: string) =>
    post<LoginResponse>('/api/auth/oauth/mfa', { mfa_token, totp_code }, { skipErrorToast: true }),
  logout: () => post<Record<string, never>>('/api/auth/logout'),
  me: (token?: string) =>
    typeof token === 'string' && token
      ? http.get<User>('/api/auth/me', { headers: { Authorization: `Bearer ${token}` }, skipErrorToast: true } as object).then((r) => r.data)
      : get<User>('/api/auth/me'),
  changePassword: (old_password: string, new_password: string) =>
    post<Record<string, never>>('/api/auth/change-password', { old_password, new_password }, { skipErrorToast: true }),
  setupTOTP: () => post<{ secret: string; otpauth_uri: string }>('/api/auth/totp/setup', {}),
  enableTOTP: (code: string) => post<{ totp_enabled: boolean }>('/api/auth/totp/enable', { code }),
  disableTOTP: (body: { password?: string; code?: string }) => post<{ totp_enabled: boolean; token?: string }>('/api/auth/totp/disable', body),
  publicInfo: () => get<PublicInfo>('/api/public/info'),
};
