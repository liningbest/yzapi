import { del, get, patch, post, put } from './client';
import type {
  AnnouncementItem,
  BalanceEntry,
  ApiKey,
  CallLog,
  CreateKeyResponse,
  ListResponse,
  MyGroup,
  UsageResponse,
  UserLogParams,
  UserModelsResponse,
  UserUsageParams,
  KeyInput,
} from '@/types';

const U = '/api/user';

export const userApi = {
  models: () => get<UserModelsResponse>(`${U}/models`),
  keys: () => get<ApiKey[]>(`${U}/keys`),
  createKey: (body: KeyInput) => post<CreateKeyResponse>(`${U}/keys`, body),
  updateKey: (id: number, body: KeyInput) => put<ApiKey>(`${U}/keys/${id}`, body),
  setKeyEnabled: (id: number, enabled: boolean) => patch<ApiKey>(`${U}/keys/${id}/enabled`, { enabled }),
  removeKey: (id: number) => del<void>(`${U}/keys/${id}`),
  usage: (params: UserUsageParams) => get<UsageResponse>(`${U}/usage`, params),
  logs: (params: UserLogParams) => get<ListResponse<CallLog>>(`${U}/logs`, params),
  group: () => get<MyGroup>(`${U}/group`),
  balance: () => get<{ balance_enabled: boolean; balance: number; balance_micros: number; currency: string }>(`${U}/balance`),
  balanceHistory: (kind: string, page: number) => get<ListResponse<BalanceEntry> & { currency: string }>(
    `${U}/balance/history`, { kind, page, page_size: 15 }),
  redeem: (code: string) =>
    post<{ credited: number; balance?: number; currency: string; balance_unavailable?: boolean }>(`${U}/redeem`, { code }),
  announcements: () => get<ListResponse<AnnouncementItem>>(`${U}/announcements`),
};
