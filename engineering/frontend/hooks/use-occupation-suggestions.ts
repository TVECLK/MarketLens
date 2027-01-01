"use client";

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ENV } from "@/config/env";
import { fetchJson } from "@/lib/fetch-json";
import {
  OCCUPATION_SUGGESTIONS_QUERY_ROOT,
  OCCUPATION_SUGGESTIONS_REFETCH_MS,
} from "@/lib/occupation-suggestions";
import type { OccupationSuggestionListResponse } from "@/types/kpi";

const URL = `${ENV.NEXT_PUBLIC_API_BASE_URL}/occupation/suggestions`;

const LIST_KEY = [OCCUPATION_SUGGESTIONS_QUERY_ROOT, "list"] as const;

/**
 * The job roles waiting to be added to the occupation classification, re-fetched every few minutes.
 * Pass `enabled: false` for a user who may not read them (the request would only be refused).
 * The popup and the panel use this same query, so they share one cached list.
 */
export function useOccupationSuggestions(enabled: boolean) {
  return useQuery<OccupationSuggestionListResponse>({
    queryKey: LIST_KEY,
    enabled,
    refetchInterval: OCCUPATION_SUGGESTIONS_REFETCH_MS,
    queryFn: ({ signal }) =>
      fetchJson<OccupationSuggestionListResponse>(URL, { signal, errorMessage: "Failed to load new job roles" }),
  });
}

/** Marks the suggestions list stale, e.g. after a role was added from one or a suggestion was rejected. */
export function useRefreshOccupationSuggestions() {
  const queryClient = useQueryClient();
  return () => queryClient.invalidateQueries({ queryKey: [OCCUPATION_SUGGESTIONS_QUERY_ROOT] });
}

/** Rejects (deletes) a suggestion. The role comes back if a later crawl finds it again. */
export function useRejectOccupationSuggestion() {
  const refresh = useRefreshOccupationSuggestions();
  return useMutation({
    mutationFn: (id: number) =>
      fetchJson<{ message: string }>(`${URL}/${id}`, { method: "DELETE", errorMessage: "Failed to reject the job role" }),
    onSuccess: refresh,
  });
}
