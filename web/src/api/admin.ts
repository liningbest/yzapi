import { del, get, http, patch, post, put } from './client';
import type {
  BackupInfo,
  BackupList,
  BackupSettings,
  ConfigRestoreResult,
  PriceImportOptions,
  PriceImportResult,
  ModelMapping,
  CatalogStatus,
  ReasoningInfo,
  Account,
  AccountInput,
  AccountListParams,
  AccountTestResult,
  AdminUser,
  AllSettings,
  AuditLog,
  AuditLogListParams,
  BasicSettings,
  BuildResult,
  CallLog,
  ComplianceSample,
  ComplianceSampleInput,
  ComplianceSettings,
  ComplianceTestResult,
  DiscoverInput,
  ElasticsearchSettings,
  EsStatus,
  EsTestResult,
  ListResponse,
  LogFilters,
  LogListParams,
  LogDiagnostics,
  ModelGroup,
  ModelGroupInput,
  OverviewLive,
  OverviewUsage,
  PageParams,
  PerformanceSettings,
  PolicyGroup,
  PolicyGroupInput,
  Provider,
  RangeKey,
  RoutableModel,
  RouteDecision,
  RouteDecisionListParams,
  RoutePreview,
  RouteSample,
  RouteSampleInput,
  RouteSampleListParams,
  RouteStats,
  SensitiveWord,
  SensitiveWordInput,
  SmartRouteSettings,
  SystemInfo,
  UsageParams,
  UsageResponse,
  UserCreateInput,
  UserGroup,
  UserGroupInput,
  UserListParams,
  UserUpdateInput,
  VectorSettings,
  VectorTestResult,
  WordListParams,
  ModelPrice,
  ConfigSnapshotRow,
  ConfigSnapshotDetail,
  CacheCheckResult,
  ModelPriceInput,
  PricingSettings,
  ActivationStatus,
  AccountErrorEntry,
  LogBodyResponse,
  OperationSettings,
  RedemptionCodeItem,
  InviteCodeItem,
  AnnouncementItem,
} from '@/types';

const A = '/api/admin';

export const overviewApi = {
  live: () => get<OverviewLive>(`${A}/overview/live`, undefined, { skipErrorToast: true }),
  usage: (range: RangeKey) => get<OverviewUsage>(`${A}/overview/usage`, { range }),
};

export const providersApi = {
  list: () => get<Provider[]>(`${A}/providers`),
  models: () => get<RoutableModel[]>(`${A}/models`),
};

export interface ProbeResult {
  status: 'verified' | 'accepted' | 'unknown' | 'unsupported';
  reason: string;
  http?: number;
  proof?: string;
  steps?: { stage: string; http: number }[];
  cleanup_failed?: boolean;
  control?: string;
  reported?: string;
  output_limit?: boolean;
  correction?: string;
  cache_read?: boolean;
  cache_write?: boolean;
}
export interface ProbeRecord {
  id: number; kind: string; key_index: number; created_at: string; result: ProbeResult;
  attempts: number; stale: boolean; retry: boolean;
}
export interface CapabilityCheck {
  revision: string;
  enabled: string[];
  listed?: string[];
  key_count: number;
  latency_ms: number;
  result: ProbeResult & { status: 'verified' | 'unknown' | 'unsupported' };
}

export const accountsApi = {
  list: (params: AccountListParams) => get<ListResponse<Account>>(`${A}/accounts`, params),
  get: (id: number) => get<Account>(`${A}/accounts/${id}`),
  create: (body: AccountInput) => post<Account>(`${A}/accounts`, body),
  update: (id: number, body: AccountInput) => put<Account>(`${A}/accounts/${id}`, body),
  remove: (id: number) => del<void>(`${A}/accounts/${id}`),
  setEnabled: (id: number, enabled: boolean) => patch<Account>(`${A}/accounts/${id}/enabled`, { enabled }),
  resetHealth: (id: number) => post<Account>(`${A}/accounts/${id}/reset-health`),
  discover: (body: DiscoverInput) =>
    post<{ models: string[]; catalog_status?: CatalogStatus; reasoning?: Record<string, ReasoningInfo>; status?: Record<string, ActivationStatus> }>(`${A}/accounts/discover`, body, { skipErrorToast: true }),
  test: (body: AccountInput) => post<AccountTestResult>(`${A}/accounts/test`, body, { skipErrorToast: true }),
  cacheCheck: (id: number, model: string) => post<CacheCheckResult>(`${A}/accounts/${id}/cache-check`, { model }, { skipErrorToast: true }),
  testModel: (id: number, model: string, native_probe = false, probe_kind?: string) =>
    post<AccountTestResult>(`${A}/accounts/${id}/test-model`, { model, native_probe, probe_kind }, { skipErrorToast: true, timeout: probe_kind === 'server_video' || probe_kind === 'cpa_video' ? 165_000 : 60_000 }),
  probeHistory: (id: number, mapping_id: number) => get<ProbeRecord[]>(`${A}/accounts/${id}/probe-history`, { mapping_id }),
  retryCleanup: (id: number, mapping: number, probe: number) =>
    post<{ ok: boolean }>(`${A}/accounts/${id}/probe-history/${probe}/retry?mapping_id=${mapping}`, {}),
  checkEffort: async (id: number, mapping_id: number, protocol: string, level: string, key_index: number, revision: string, signal: AbortSignal) =>
    (await http.post<{ revision: string; key_count: number; result: ProbeResult }>(
      `${A}/accounts/${id}/test-effort`, { mapping_id, protocol, level, key_index, revision }, { signal, skipErrorToast: true, timeout: 55000 } as object)).data,
  checkCapability: async (id: number, mapping_id: number, kind: string, key_index: number, revision: string, signal: AbortSignal) =>
    (await http.post<CapabilityCheck>(`${A}/accounts/${id}/test-capability`, { mapping_id, kind, key_index, revision },
      { signal, skipErrorToast: true, timeout: kind === 'server_video' ? 165_000 : 60_000 } as object)).data,
  applyCapabilities: (id: number, mapping_id: number, revision: string, changes: Record<string, boolean>, proofs: Record<string, string[]>) =>
    patch<{ ok: boolean }>(`${A}/accounts/${id}/mapping-capabilities`, { mapping_id, revision, changes, proofs }),
  updateMappings: (id: number, mappings: ModelMapping[]) => put<Account>(`${A}/accounts/${id}/mappings`, { mappings }),
};

export const modelGroupsApi = {
  list: (params?: { type?: string; q?: string } & PageParams) =>
    get<ListResponse<ModelGroup>>(`${A}/model-groups`, params),
  get: (id: number) => get<ModelGroup>(`${A}/model-groups/${id}`),
  create: (body: ModelGroupInput) => post<ModelGroup>(`${A}/model-groups`, body),
  update: (id: number, body: ModelGroupInput) => put<ModelGroup>(`${A}/model-groups/${id}`, body),
  remove: (id: number) => del<void>(`${A}/model-groups/${id}`),
};

export const usersApi = {
  list: (params: UserListParams) => get<ListResponse<AdminUser>>(`${A}/users`, params),
  create: (body: UserCreateInput) => post<AdminUser>(`${A}/users`, body),
  update: (id: number, body: UserUpdateInput) => put<AdminUser>(`${A}/users/${id}`, body),
  remove: (id: number) => del<void>(`${A}/users/${id}`),
  setEnabled: (id: number, enabled: boolean) => patch<AdminUser>(`${A}/users/${id}/enabled`, { enabled }),
  resetPassword: (id: number, password: string) => post<void>(`${A}/users/${id}/reset-password`, { password }),
  unlock: (id: number) => post<void>(`${A}/users/${id}/unlock`),
};

export const userGroupsApi = {
  list: (params?: PageParams & { q?: string }) => get<ListResponse<UserGroup>>(`${A}/user-groups`, params),
  create: (body: UserGroupInput) => post<UserGroup>(`${A}/user-groups`, body),
  update: (id: number, body: UserGroupInput) => put<UserGroup>(`${A}/user-groups/${id}`, body),
  remove: (id: number) => del<void>(`${A}/user-groups/${id}`),
  setEnabled: (id: number, enabled: boolean) => patch<UserGroup>(`${A}/user-groups/${id}/enabled`, { enabled }),
};

export const routeApi = {
  samples: (params: RouteSampleListParams) => get<ListResponse<RouteSample>>(`${A}/route/samples`, params),
  createSample: (body: RouteSampleInput) => post<RouteSample>(`${A}/route/samples`, body),
  updateSample: (id: number, body: RouteSampleInput) => put<RouteSample>(`${A}/route/samples/${id}`, body),
  removeSample: (id: number) => del<void>(`${A}/route/samples/${id}`),
  batchSamples: (items: { label: string; text: string; note?: string }[], build_vector: boolean) =>
    post<{ created: number }>(`${A}/route/samples/batch`, { items, build_vector }),
  build: (body: { ids?: number[]; all?: boolean }) => post<BuildResult>(`${A}/route/samples/build`, body),
  preview: (text: string) => post<RoutePreview>(`${A}/route/preview`, { text }),
  decisions: (params: RouteDecisionListParams) => get<ListResponse<RouteDecision>>(`${A}/route/decisions`, params),
  decision: (id: number) => get<RouteDecision>(`${A}/route/decisions/${id}`),
  stats: (range: RangeKey) => get<RouteStats>(`${A}/route/stats`, { range }),
};

export const complianceApi = {
  policyGroups: (params?: PageParams & { q?: string }) =>
    get<ListResponse<PolicyGroup>>(`${A}/compliance/policy-groups`, params),
  createPolicyGroup: (body: PolicyGroupInput) => post<PolicyGroup>(`${A}/compliance/policy-groups`, body),
  updatePolicyGroup: (id: number, body: PolicyGroupInput) =>
    put<PolicyGroup>(`${A}/compliance/policy-groups/${id}`, body),
  removePolicyGroup: (id: number) => del<void>(`${A}/compliance/policy-groups/${id}`),
  setPolicyGroupEnabled: (id: number, enabled: boolean) =>
    patch<PolicyGroup>(`${A}/compliance/policy-groups/${id}/enabled`, { enabled }),

  words: (params: WordListParams) => get<ListResponse<SensitiveWord>>(`${A}/compliance/words`, params),
  createWord: (body: SensitiveWordInput) => post<SensitiveWord>(`${A}/compliance/words`, body),
  updateWord: (id: number, body: SensitiveWordInput) => put<SensitiveWord>(`${A}/compliance/words/${id}`, body),
  removeWord: (id: number) => del<void>(`${A}/compliance/words/${id}`),
  setWordEnabled: (id: number, enabled: boolean) =>
    patch<SensitiveWord>(`${A}/compliance/words/${id}/enabled`, { enabled }),
  batchWords: (policy_group_id: number, words: string[]) =>
    post<{ created: number }>(`${A}/compliance/words/batch`, { policy_group_id, words }),

  samples: (params: PageParams & { policy_group_id?: number; q?: string; vectorized?: boolean }) =>
    get<ListResponse<ComplianceSample>>(`${A}/compliance/samples`, params),
  createSample: (body: ComplianceSampleInput) => post<ComplianceSample>(`${A}/compliance/samples`, body),
  updateSample: (id: number, body: ComplianceSampleInput) =>
    put<ComplianceSample>(`${A}/compliance/samples/${id}`, body),
  removeSample: (id: number) => del<void>(`${A}/compliance/samples/${id}`),
  buildSamples: (body: { ids?: number[]; all?: boolean }) => post<BuildResult>(`${A}/compliance/samples/build`, body),

  auditLogs: (params: AuditLogListParams) => get<ListResponse<AuditLog>>(`${A}/compliance/audit-logs`, params),
  auditLog: (id: number) => get<AuditLog>(`${A}/compliance/audit-logs/${id}`),
  test: (text: string) => post<ComplianceTestResult>(`${A}/compliance/test`, { text }),
};

export const logsApi = {
  list: (params: LogListParams) => get<ListResponse<CallLog>>(`${A}/logs`, params),
  get: (id: number) => get<CallLog>(`${A}/logs/${id}`),
  body: (id: number) => get<LogBodyResponse>(`${A}/logs/${id}/body`, undefined, { skipErrorToast: true }),
  diagnostics: (params: LogListParams) => get<LogDiagnostics>(`${A}/logs/diagnostics`, params),
  filters: () => get<LogFilters>(`${A}/logs/filters`),
};

export const usageApi = {
  query: (params: UsageParams) => get<UsageResponse>(`${A}/usage`, params),
};

export const runtimeApi = {
  /** Recovery after a committed write whose runtime refresh failed. */
  reload: () => post<{ reloaded: string[] }>(`${A}/runtime/reload`, {}),
};

export const backupApi = {
  list: () => get<BackupList>(`${A}/backups`),
  create: () => post<BackupInfo>(`${A}/backups`, {}),
  remove: (name: string) => del<{ deleted: boolean }>(`${A}/backups/${encodeURIComponent(name)}`),
  /** Downloads through the authenticated client and hands the browser a blob (no token in the URL). */
  download: async (name: string) => {
    const r = await http.get(`${A}/backups/${encodeURIComponent(name)}/download`, { responseType: 'blob', timeout: 0 });
    const url = URL.createObjectURL(r.data as Blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = name;
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 10_000);
  },
  /** Stages the archive; the server exits afterwards and comes back restored. */
  restore: (file: File) => {
    const fd = new FormData();
    fd.append('file', file);
    return http.post<{ staged: boolean; restart: string }>(`${A}/backups/restore`, fd, { headers: { 'Content-Type': 'multipart/form-data' }, timeout: 0 }).then((r) => r.data);
  },
};

export const configSnapshotsApi = {
  list: () => get<{ items: ConfigSnapshotRow[]; total: number }>(`${A}/config/snapshots`),
  create: (reason: string) => post<unknown>(`${A}/config/snapshots`, { reason }),
  get: (id: number) => get<ConfigSnapshotDetail>(`${A}/config/snapshots/${id}`),
  restore: (id: number) => post<ConfigRestoreResult>(`${A}/config/snapshots/${id}/restore`, {}),
};

export const pricesApi = {
  list: (q?: string) => get<{ items: ModelPrice[]; total: number; builtin_updated: string; currency: string }>(`${A}/prices`, q ? { q } : undefined),
  create: (body: ModelPriceInput) => post<ModelPrice>(`${A}/prices`, body),
  update: (id: number, body: ModelPriceInput) => put<ModelPrice>(`${A}/prices/${id}`, body),
  remove: (id: number) => del(`${A}/prices/${id}`),
  resetBuiltin: () => post<{ builtin_updated: string }>(`${A}/prices/reset-builtin`, {}),
  /** Preview only: downloads the catalog and returns a plan bound to a plan_id. */
  importPreview: (body: { source: string; url?: string } & PriceImportOptions) => post<PriceImportResult>(`${A}/prices/import`, body),
  importPreviewFile: (file: File, opts: PriceImportOptions) => {
    const fd = new FormData();
    fd.append('file', file);
    fd.append('overwrite_edited', opts.overwrite_edited ? '1' : '0');
    fd.append('overwrite_currency', opts.overwrite_currency ? '1' : '0');
    return http.post<PriceImportResult>(`${A}/prices/import-file`, fd, { headers: { 'Content-Type': 'multipart/form-data' } }).then((r) => r.data);
  },
  /** Writes exactly the previewed catalog; the server re-plans inside the transaction. */
  importApply: (body: { plan_id: string; sha256: string }) => post<PriceImportResult>(`${A}/prices/import/apply`, body),
};

export const settingsApi = {
  all: () => get<AllSettings>(`${A}/settings`),
  savePricing: (body: PricingSettings) => put<PricingSettings>(`${A}/settings/pricing`, body),
  saveBasic: (body: BasicSettings) => put<BasicSettings>(`${A}/settings/basic`, body),
  saveBackup: (body: BackupSettings) => put<BackupSettings>(`${A}/settings/backup`, body),
  savePerformance: (body: PerformanceSettings) => put<PerformanceSettings>(`${A}/settings/performance`, body),
  saveVector: (body: VectorSettings) => put<VectorSettings>(`${A}/settings/vector`, body),
  testVector: (body: VectorSettings) => post<VectorTestResult>(`${A}/settings/vector/test`, body, { skipErrorToast: true }),
  saveSmartRoute: (body: SmartRouteSettings) => put<SmartRouteSettings>(`${A}/settings/smart_route`, body),
  saveCompliance: (body: ComplianceSettings) => put<ComplianceSettings>(`${A}/settings/compliance`, body),
  saveElasticsearch: (body: ElasticsearchSettings) =>
    put<ElasticsearchSettings>(`${A}/settings/elasticsearch`, body),
  saveOperation: (body: OperationSettings) =>
    put<OperationSettings>(`${A}/settings/operation`, body),
  testElasticsearch: (body: ElasticsearchSettings) =>
    post<EsTestResult>(`${A}/settings/elasticsearch/test`, body, { skipErrorToast: true }),
  esStatus: () => get<EsStatus>(`${A}/settings/elasticsearch/status`, undefined, { skipErrorToast: true }),
};

export const operationApi = {
  accountErrors: (id: number) => get<{ items: AccountErrorEntry[] }>(`${A}/accounts/${id}/errors`),
  adjustUserBalance: (id: number, amount: number) =>
    post<{
      user_id: number;
      adjusted?: boolean;
      balance?: number;
      balance_micros?: number;
      balance_unavailable?: boolean;
    }>(`${A}/users/${id}/balance`, { amount }),
  redemptionCodes: () => get<ListResponse<RedemptionCodeItem>>(`${A}/redemption-codes`),
  createRedemptionCodes: (body: { count: number; amount: number; max_uses?: number; note?: string }) =>
    post<{ codes: string[]; amount: number; count: number }>(`${A}/redemption-codes`, body),
  deleteRedemptionCode: (id: number) => del<void>(`${A}/redemption-codes/${id}`),
  inviteCodes: () => get<ListResponse<InviteCodeItem>>(`${A}/invite-codes`),
  createInviteCode: (body: { code?: string; max_uses?: number; note?: string }) =>
    post<InviteCodeItem>(`${A}/invite-codes`, body),
  deleteInviteCode: (id: number) => del<void>(`${A}/invite-codes/${id}`),
  announcements: () => get<ListResponse<AnnouncementItem>>(`${A}/announcements`),
  createAnnouncement: (body: { title: string; content: string; level?: string; group_id?: number; pinned?: boolean }) =>
    post<AnnouncementItem>(`${A}/announcements`, body),
  deleteAnnouncement: (id: number) => del<void>(`${A}/announcements/${id}`),
};

export const systemApi = {
  info: () => get<SystemInfo>(`${A}/system/info`),
};
