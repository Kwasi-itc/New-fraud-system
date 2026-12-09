"use client";

import { useMemo, useRef } from "react";

import { createUuid } from "@/lib/create-uuid";

/**
 * One Idempotency-Key per user submission: the same key is sent again when the
 * user retries an identical submission after an ambiguous failure (a network
 * error or a 5xx, where the server may have created it), and a new key is used
 * as soon as the submission changes, succeeds or gets a definite refusal.
 */
export function useSubmissionKey() {
  const pending = useRef<{ signature: string; key: string } | null>(null);
  return useMemo(() => ({
    /** The key for this request body: reused only for an identical body still awaiting a definite answer. */
    keyFor(body: unknown) {
      const signature = JSON.stringify(body);
      if (pending.current?.signature !== signature) pending.current = { signature, key: createUuid() };
      return pending.current.key;
    },
    /** Ends the submission (a success or a definite refusal): the next one gets a new key. */
    settle() {
      pending.current = null;
    },
  }), []);
}
