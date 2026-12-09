
export type IngestionApiErrorEnvelope = {
  error: {
    code: string;
    message: string;
  };
};

export type UploadLog = {
  id: string;
  tenant_id: string;
  object_type: string;
  mode: string;
  filename: string;
  content_type: string;
  status: "pending" | "uploaded" | "processing" | "completed" | "failed";
  total_rows: number;
  successful_rows: number;
  failed_rows: number;
  attempt_count: number;
  error_message?: string | null;
};

export type IngestedRecord = Record<string, unknown>;

/** A behavioural profile definition with its rollup (ingestion openapi.yaml, ProfileWithRollup). */
export type ProfileDefinitionWithRollup = {
  profile: {
    tenant_id?: string;
    definition_id: string;
    name: string;
    scope: "entity" | "peer_group";
    /** For peer_group scope, the entity-scope definition it belongs to. */
    entity_definition_id?: string;
    segment_field?: string;
    value_window_days: number;
    hourly_window_days: number;
    cap_quantile?: number;
    min_samples: number;
    last_refreshed_at?: string;
    last_full_sweep_at?: string;
    created_at?: string;
    updated_at?: string;
  };
  rollup: {
    tenant_id?: string;
    id: string;
    table_name: string;
    group_field: string;
    time_field: string;
    value_field: string;
    value_type: "int" | "float" | "lookup_count";
    purpose?: "aggregate" | "profile";
    partition_field?: string;
    model_version?: string;
    status: "capturing" | "backfilling" | "ready" | "disabled";
    created_at?: string;
    updated_at?: string;
    /** Progress of the current or last chunked backfill run; absent before the first run. */
    backfill?: RollupBackfillProgress;
  };
};

/**
 * RollupBackfillProgress: rows_estimate is the planner's estimate when the run
 * started (rows_scanned may exceed it); while the rollup is backfilling,
 * rows_scanned / rows_estimate approximates completion.
 */
export type RollupBackfillProgress = {
  run_id: string;
  started_at: string;
  /** Time of the last committed chunk. */
  updated_at: string | null;
  /** Set when the run made the definition ready. */
  completed_at: string | null;
  rows_scanned: number;
  rows_estimate: number | null;
  chunks: number;
};

/** One keyset page of a definition list; next_cursor is null on the last page. */
export type DefinitionPage<T> = { definitions: T[]; next_cursor?: string | null };

/** A create answered by the server, and whether it replayed an earlier identical create (Idempotent-Replayed). */
export type IdempotentCreate<T> = { value: T; replayed: boolean };

export type SeenValueMarkerBackfill = {
  state: "pending" | "running" | "complete" | "not_needed" | "skipped";
  records_scanned: number;
  markers_created: number;
  updated_at?: string;
  completed_at?: string;
};

/** A seen-value set definition (ingestion openapi.yaml, SeenValueSetDefinition). */
export type SeenValueSetDefinition = {
  tenant_id?: string;
  id: string;
  name: string;
  table_name: string;
  entity_field: string;
  value_field: string;
  cardinality_cap: number;
  retention_days: number;
  model_version?: string;
  status: "active" | "disabled";
  /** Earliest ingestion time from which every sighting is guaranteed to be recorded. */
  coverage_start_at: string;
  marker_backfill?: SeenValueMarkerBackfill;
  created_at?: string;
  updated_at?: string;
};

/** POST /v1/tenants/{tenantId}/profiles (requires ingest:write). */
export type CreateProfileRequest = {
  name: string;
  table_name: string;
  entity_field: string;
  time_field: string;
  value_field: string;
  partition_field?: string;
  segment_field?: string;
  value_window_days?: number;
  hourly_window_days?: number;
  cap_quantile?: number;
  min_samples?: number;
  expected_model_revision?: string;
};

/** POST /v1/tenants/{tenantId}/seen-value-sets (requires ingest:write). */
export type CreateSeenValueSetRequest = {
  name: string;
  table_name: string;
  entity_field: string;
  value_field: string;
  cardinality_cap?: number;
  retention_days?: number;
  expected_model_revision?: string;
};

/** Profile and seen-value set names: lowercase identifier, at most 63 characters. */
export const STATISTICAL_DEFINITION_NAME = /^[a-z][a-z0-9_]{0,62}$/;

/**
 * A failed ingestion request. The statistical definition endpoints answer
 * {"error": string} (409 conflicts add current/expected_model_revision); other
 * ingestion endpoints answer {"error": {code, message}}.
 */
export class IngestionApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly body: unknown
  ) {
    super(message);
    this.name = "IngestionApiError";
  }

  /** Machine code of a statistical definition error (invalid_idempotency_key, idempotency_key_reused, invalid_limit, invalid_cursor). */
  get code(): string | undefined {
    const value = (this.body as { code?: unknown } | null)?.code;
    if (typeof value === "string") return value;
    const nested = (this.body as { error?: { code?: unknown } } | null)?.error;
    return typeof nested === "object" && nested && typeof nested.code === "string" ? nested.code : undefined;
  }

  /** The data-model revision the server holds, when an expected_model_revision check failed. */
  get currentModelRevision(): string | undefined {
    const value = (this.body as { current_model_revision?: unknown } | null)?.current_model_revision;
    return typeof value === "string" ? value : undefined;
  }
}

async function ingestionFetch<T>(path: string, init?: RequestInit): Promise<T> {
  return (await ingestionRequest<T>(path, init)).value;
}

async function ingestionRequest<T>(path: string, init?: RequestInit): Promise<{ value: T; response: Response }> {
  const headers = new Headers(init?.headers);
  headers.set("Accept", "application/json");

  if (!(init?.body instanceof FormData) && init?.body && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }

  const response = await fetch(
    `/api/ingestion${path.replace(/^\/v1/, "")}`,
    {
    ...init,
    headers,
    credentials: "same-origin",
    cache: "no-store",
    }
  );

  if (!response.ok) {
    const errorBody = (await response.json().catch(() => null)) as
      | IngestionApiErrorEnvelope
      | { error: string }
      | null;
    throw new IngestionApiError(
      response.status,
      (typeof errorBody?.error === "string" ? errorBody.error : errorBody?.error?.message) ?? `Request failed with status ${response.status}`,
      errorBody
    );
  }

  if (response.status === 204) {
    return { value: undefined as T, response };
  }

  return { value: (await response.json()) as T, response };
}

/** A create sent with an Idempotency-Key; a 200 with Idempotent-Replayed: true replays the original 201 body. */
async function idempotentCreate<T>(path: string, body: unknown, idempotencyKey: string): Promise<IdempotentCreate<T>> {
  const { value, response } = await ingestionRequest<T>(path, { method: "POST", body: JSON.stringify(body), headers: { "Idempotency-Key": idempotencyKey } });
  return { value, replayed: response.headers.get("Idempotent-Replayed") === "true" };
}

function pageQuery(options?: { cursor?: string | null; limit?: number }) {
  const params = new URLSearchParams();
  if (options?.limit != null) params.set("limit", String(options.limit));
  if (options?.cursor) params.set("cursor", options.cursor);
  const query = params.toString();
  return query ? `?${query}` : "";
}

export const ingestionApi = {
  uploadCsv: async ({
    tenantId,
    objectType,
    file,
    mode,
  }: {
    tenantId: string;
    objectType: string;
    file: File;
    mode?: "create" | "patch";
  }) => {
    const formData = new FormData();
    formData.append("file", file);

    const searchParams = new URLSearchParams();
    if (mode === "patch") {
      searchParams.set("mode", "patch");
    }

    const suffix = searchParams.toString() ? `?${searchParams.toString()}` : "";

    return ingestionFetch<{ upload_log: UploadLog }>(
      `/v1/tenants/${tenantId}/ingest/${objectType}/csv${suffix}`,
      {
        method: "POST",
        body: formData,
      }
    );
  },
  listUploadLogs: async ({
    tenantId,
    objectType,
  }: {
    tenantId: string;
    objectType: string;
  }) =>
    ingestionFetch<{ upload_logs: UploadLog[] }>(
      `/v1/tenants/${tenantId}/ingest/${objectType}/upload-logs`
    ),
  getUploadLog: async (uploadLogId: string) =>
    ingestionFetch<{ upload_log: UploadLog }>(`/v1/upload-logs/${uploadLogId}`),
  getRecord: async ({
    tenantId,
    objectType,
    objectId,
  }: {
    tenantId: string;
    objectType: string;
    objectId: string;
    }) =>
    ingestionFetch<{ record: IngestedRecord }>(
      `/v1/tenants/${tenantId}/records/${encodeURIComponent(objectType)}/${encodeURIComponent(objectId)}`
    ),
  listRecords: async ({
    tenantId,
    objectType,
    limit = 25,
  }: {
    tenantId: string;
    objectType: string;
    limit?: number;
  }) =>
    ingestionFetch<{ records: IngestedRecord[] }>(
      `/v1/tenants/${tenantId}/records/${encodeURIComponent(objectType)}?limit=${limit}`
    ),
  /** One page of the tenant's profile definitions (all scopes and statuses), in (name, scope) order. Requires records:read. */
  listProfiles: async (tenantId: string, options?: { cursor?: string | null; limit?: number }) =>
    ingestionFetch<DefinitionPage<ProfileDefinitionWithRollup>>(`/v1/tenants/${tenantId}/profiles${pageQuery(options)}`),
  /** One page of the tenant's seen-value sets (all statuses), in name order. Requires records:read. */
  listSeenValueSets: async (tenantId: string, options?: { cursor?: string | null; limit?: number }) =>
    ingestionFetch<DefinitionPage<SeenValueSetDefinition>>(`/v1/tenants/${tenantId}/seen-value-sets${pageQuery(options)}`),
  /** Creates an entity profile (and a peer-group profile when segment_field is given). Requires ingest:write. */
  createProfile: async (tenantId: string, request: CreateProfileRequest, idempotencyKey: string) =>
    idempotentCreate<{ definitions: ProfileDefinitionWithRollup[] }>(`/v1/tenants/${tenantId}/profiles`, request, idempotencyKey),
  /** Disables the entity and peer-group definitions of a profile. Requires ingest:write. */
  disableProfile: async (tenantId: string, profileName: string) =>
    ingestionFetch<{ status: string }>(`/v1/tenants/${tenantId}/profiles/${encodeURIComponent(profileName)}/disable`, { method: "POST" }),
  /** Creates a seen-value set. Requires ingest:write. */
  createSeenValueSet: async (tenantId: string, request: CreateSeenValueSetRequest, idempotencyKey: string) =>
    idempotentCreate<SeenValueSetDefinition>(`/v1/tenants/${tenantId}/seen-value-sets`, request, idempotencyKey),
  /** Stops recording sightings for a set. Requires ingest:write. */
  disableSeenValueSet: async (tenantId: string, definitionId: string) =>
    ingestionFetch<{ status: string }>(`/v1/tenants/${tenantId}/seen-value-sets/${encodeURIComponent(definitionId)}/disable`, { method: "POST" }),
  queryRecords: async ({
    tenantId,
    objectType,
    field,
    value,
    limit = 25,
  }: {
    tenantId: string;
    objectType: string;
    field: string;
    value: string;
    limit?: number;
  }) =>
    ingestionFetch<{ records: IngestedRecord[] }>(
      `/v1/tenants/${tenantId}/records/${encodeURIComponent(objectType)}/search?field=${encodeURIComponent(field)}&value=${encodeURIComponent(value)}&limit=${limit}`
    ),
};
