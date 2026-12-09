"use client";

import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";

import { useWorkspaceTenant } from "@/components/workspace-session";
import { decisionEngineApi } from "@/lib/decision-engine-api";
import {
  availableFunctionNames,
  catalogueFromList,
  parseTenantFeatures,
  type RuleCatalogue,
  type TenantFeatures,
} from "@/lib/rule-catalogue";

/** The features read is cached at least as long as the backend's `max-age=60`. */
export const TENANT_FEATURES_STALE_MS = 60_000;

export const ruleCatalogueKeys = {
  functions: () => ["decision-engine", "rule-functions"] as const,
  features: (tenant: string) => ["decision-engine", "features", tenant] as const,
};

/**
 * Deployment features of the tenant (GET /v1/tenants/{tenantId}/features via
 * the decisions BFF). `features` is null while loading or after a failure:
 * callers fail open to catalogue presence and capability gating.
 */
export function useTenantFeatures(enabled = true) {
  const tenant = useWorkspaceTenant();
  const query = useQuery({
    queryKey: ruleCatalogueKeys.features(tenant),
    queryFn: async () => parseTenantFeatures(await decisionEngineApi.getTenantFeatures(tenant)),
    enabled: enabled && Boolean(tenant),
    staleTime: TENANT_FEATURES_STALE_MS,
    gcTime: 5 * TENANT_FEATURES_STALE_MS,
    retry: false,
  });
  return { features: query.data ?? null, error: query.error, isPending: query.isPending && enabled && Boolean(tenant) };
}

export type RuleCatalogueState = {
  catalogue: RuleCatalogue;
  features: TenantFeatures | null;
  featuresError: Error | null;
  /** Functions listed by the catalogue whose required feature is on (or unknown). */
  availableFunctions: ReadonlySet<string>;
  isLoading: boolean;
  error: Error | null;
};

/** The function catalogue and tenant features, shared through the query cache by every editor. */
export function useRuleCatalogue(): RuleCatalogueState {
  const tenant = useWorkspaceTenant();
  const query = useQuery({
    queryKey: ruleCatalogueKeys.functions(),
    queryFn: () => decisionEngineApi.listRuleFunctions(),
    enabled: Boolean(tenant),
  });
  const { features, error: featuresError } = useTenantFeatures();
  const list = query.data?.rule_functions;
  const catalogue = useMemo(() => catalogueFromList(list), [list]);
  const availableFunctions = useMemo(() => availableFunctionNames(catalogue, features), [catalogue, features]);
  return { catalogue, features, featuresError, availableFunctions, isLoading: query.isLoading, error: query.error };
}
