import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { ingestionApi, type DefinitionPage, type ProfileDefinitionWithRollup, type SeenValueSetDefinition } from "@/lib/ingestion-api";

export const ingestionQueryKeys = {
  uploadLogs: (tenantId: string, objectType: string) =>
    ["ingestion", "upload-logs", tenantId, objectType] as const,
  /** Profile definitions (all scopes and statuses) of the tenant. */
  profiles: (tenantId: string) => ["ingestion", "profiles", tenantId] as const,
  /** Seen-value set definitions (all statuses) of the tenant. */
  seenValueSets: (tenantId: string) => ["ingestion", "seen-value-sets", tenantId] as const,
};

export function useUploadLogsQuery(tenantId: string, objectType: string) {
  return useQuery({
    queryKey: ingestionQueryKeys.uploadLogs(tenantId, objectType),
    queryFn: () => ingestionApi.listUploadLogs({ tenantId, objectType }),
    enabled: Boolean(tenantId) && Boolean(objectType),
    refetchInterval: (query) => {
      const logs = query.state.data?.upload_logs ?? [];
      const hasActiveLog = logs.some(
        (log) => log.status === "uploaded" || log.status === "processing"
      );
      return hasActiveLog ? 4000 : false;
    },
  });
}

export function useUploadCsvMutation(tenantId: string, objectType: string) {
  const queryClient = useQueryClient();

  return useMutation({
    mutationFn: ({ file, mode }: { file: File; mode?: "create" | "patch" }) =>
      ingestionApi.uploadCsv({ tenantId, objectType, file, mode }),
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ingestionQueryKeys.uploadLogs(tenantId, objectType),
      });
    },
  });
}

/**
 * A definition list read one keyset page at a time (default page 500). The
 * caller offers "Load more" while `hasMore`, so a long list is never cut off
 * without the user knowing.
 */
function definitionPages<T>(pages: Array<DefinitionPage<T>> | undefined) {
  return (pages ?? []).flatMap((page) => page.definitions ?? []);
}

type DefinitionListOptions = { enabled?: boolean; refetchOnWindowFocus?: boolean };

export function useProfileDefinitions(tenantId: string, options: DefinitionListOptions = {}) {
  const query = useInfiniteQuery({
    queryKey: ingestionQueryKeys.profiles(tenantId),
    queryFn: ({ pageParam }) => ingestionApi.listProfiles(tenantId, { cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor ?? null,
    enabled: Boolean(tenantId) && (options.enabled ?? true),
    refetchOnWindowFocus: options.refetchOnWindowFocus,
  });
  return { query, definitions: definitionPages<ProfileDefinitionWithRollup>(query.data?.pages), hasMore: Boolean(query.hasNextPage) };
}

export function useSeenValueSetDefinitions(tenantId: string, options: DefinitionListOptions = {}) {
  const query = useInfiniteQuery({
    queryKey: ingestionQueryKeys.seenValueSets(tenantId),
    queryFn: ({ pageParam }) => ingestionApi.listSeenValueSets(tenantId, { cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor ?? null,
    enabled: Boolean(tenantId) && (options.enabled ?? true),
    refetchOnWindowFocus: options.refetchOnWindowFocus,
  });
  return { query, definitions: definitionPages<SeenValueSetDefinition>(query.data?.pages), hasMore: Boolean(query.hasNextPage) };
}
