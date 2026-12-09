"use client";
import {
  adaptationApi,
  isModelCallsDisabled,
  MODEL_CALLS_CAPABILITY,
  type AssistDeployment,
  type AssistSettingEvent,
  type AssistSettings,
} from "@/lib/adaptation-api";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { ShieldAlert, ShieldCheck } from "lucide-react";
import Link from "next/link";
import { useContext, useState } from "react";
import {
  Actor,
  AssistContext,
  Badge,
  date,
  ErrorState,
  Loading,
  Modal,
  root,
  Text,
  useRead,
} from "./shared";

// AI Assist model calls are opt-in per tenant: no tenant data is sent to a
// model provider until an administrator explicitly enables them.

const providerNames: Record<string, string> = {
  codex_cli: "Codex CLI",
  bedrock: "Amazon Bedrock",
  openrouter: "OpenRouter",
  replay: "Replay (test responses)",
};
export const providerName = (value?: string) =>
  value ? (providerNames[value] ?? value) : "Unknown provider";

/** "OpenRouter · vendor/model" or "Codex CLI (model not configured)". */
export function deploymentLabel(deployment: AssistDeployment) {
  return `${providerName(deployment.provider)}${deployment.model ? ` · ${deployment.model}` : " (model not configured)"}`;
}

export const MODEL_CALLS_OFF =
  "AI Assist model calls are off for this tenant. An administrator must enable AI Assist for this tenant before its data is sent to a model provider.";

/** The tenant's opt-in settings; shared by every AI Assist screen. */
export function useModelCallSettings() {
  return useRead<AssistSettings>("settings");
}

/** True only when settings loaded and say model calls are off. */
export function modelCallsOff(settings?: AssistSettings) {
  return settings ? !settings.model_calls_enabled : false;
}

/** Explains a 409 model_calls_disabled and refreshes the settings view. */
export function ModelCallsDisabledError() {
  return (
    <div role="alert" className="rounded-xl border border-amber-200 bg-amber-50 p-4 text-sm text-amber-900" data-testid="model-calls-disabled-error">
      <p className="font-medium">AI Assist is off for this tenant</p>
      <p className="mt-1">
        The request was refused and nothing was sent to a model provider. AI Assist model calls are off for this tenant;
        an administrator must enable AI Assist for this tenant on the <Link className="underline" href={root}>AI Assist run history</Link> page
        before its data is sent to a model provider.
      </p>
    </div>
  );
}

/** Renders a request error; the opt-in refusal gets its own explanation. */
export function RequestError({ error, retry }: { error: unknown; retry: () => void }) {
  return isModelCallsDisabled(error) ? <ModelCallsDisabledError /> : <ErrorState error={error} retry={retry} />;
}

/** Invalidates settings after a model-call refusal so every screen updates. */
export function useRefreshOnModelCallsDisabled() {
  const { tenant, scope } = useContext(AssistContext);
  const client = useQueryClient();
  return async (error: unknown) => {
    if (isModelCallsDisabled(error))
      await client.invalidateQueries({ queryKey: ["adaptation", scope, tenant, "settings"] });
  };
}

/** One-line state shown on AI Assist screens other than run history. */
export function ModelCallsBanner() {
  const settings = useModelCallSettings();
  if (!modelCallsOff(settings.data)) return null;
  return (
    <div className="ai-note amber mb-[18px]" role="status" data-testid="model-calls-banner">
      <ShieldAlert className="size-4 shrink-0" />
      <span>
        AI Assist is off for this tenant. Saved runs and proposals stay readable; no review or setup suggestion sends this
        tenant&apos;s data to a model provider until an administrator enables AI Assist on the{" "}
        <Link className="underline" href={root}>run history</Link> page.
      </span>
    </div>
  );
}

function eventLabel(event: AssistSettingEvent) {
  return event.model_calls_enabled ? "Enabled" : "Disabled";
}

function EventActor({ event }: { event: AssistSettingEvent }) {
  if (event.actor_id.startsWith("migration:"))
    return <span>the upgrade that made AI Assist opt-in</span>;
  return <Actor id={event.actor_id} name={event.actor_name ?? undefined} />;
}

/** Confirmation that names where tenant data goes before enabling. */
function EnableDialog({
  settings,
  onClose,
}: {
  settings: AssistSettings;
  onClose: () => void;
}) {
  const { tenant, scope } = useContext(AssistContext);
  const client = useQueryClient();
  const [reason, setReason] = useState("");
  const [confirmed, setConfirmed] = useState(false);
  const enable = !settings.model_calls_enabled;
  const deployment = settings.deployment ?? null;
  const refresh = () =>
    Promise.all(
      ["settings", "settings/events"].map((resource) =>
        client.invalidateQueries({ queryKey: ["adaptation", scope, tenant, resource] }),
      ),
    );
  const mutation = useMutation({
    mutationFn: () =>
      adaptationApi.updateSettings(tenant, {
        model_calls_enabled: enable,
        reason: reason.trim(),
        expected_version: settings.version,
      }),
    onSuccess: async () => {
      await refresh();
      onClose();
    },
    onError: async (e) => {
      if (e instanceof DecisionEngineApiError && e.status === 409) await refresh();
    },
  });
  const title = enable ? "Enable AI Assist for this tenant" : "Disable AI Assist for this tenant";
  const destination = deployment ? deploymentLabel(deployment) : null;
  return (
    <Modal title={title} narrow onClose={() => { if (!mutation.isPending) onClose(); }}>
      {enable ? (
        <>
          <p className="ai-copy" data-testid="enable-destination">
            {destination ? (
              <>
                Enabling AI Assist sends this tenant&apos;s data to <strong><Text>{providerName(deployment!.provider)}</Text></strong>
                {deployment!.model ? <> using the model <strong><Text>{deployment!.model}</Text></strong></> : <> (no model id is configured; the provider&apos;s default model is used)</>}.
              </>
            ) : (
              <>
                No AI Assist worker has reported its model provider yet, so the provider and model that will receive this
                tenant&apos;s data are not known here. Enable only if you know which provider this deployment is configured to use.
              </>
            )}
          </p>
          <p className="ai-copy">
            Data sent includes the tenant&apos;s data-model metadata, sampled transaction evidence, decision outcomes and rule
            results for each review window, and any business description entered for a setup suggestion. The provider may be
            a third party. Scheduled reviews, manual reviews and setup suggestions start using model calls once enabled.
          </p>
          {deployment ? (
            <p className="ai-cell-sub">
              Reported by the AI Assist worker {date(deployment.reported_at)} · scheduled reviews{" "}
              {deployment.scheduled_reviews_enabled ? "on" : "off"}
            </p>
          ) : null}
        </>
      ) : (
        <p className="ai-copy">
          Disabling stops new manual reviews, setup suggestions and scheduled reviews from sending this tenant&apos;s data to
          the model provider. Saved runs and proposals stay available.
        </p>
      )}
      <label className="ai-field">
        Reason (optional, recorded in the audit history)
        <textarea
          aria-label="Reason for the change"
          rows={2}
          maxLength={2000}
          value={reason}
          disabled={mutation.isPending}
          onChange={(e) => setReason(e.target.value)}
          className="mt-2 block w-full rounded-lg border border-slate-200 p-3 font-normal"
        />
      </label>
      {enable ? (
        <label className="ai-row mt-3 text-sm">
          <input
            type="checkbox"
            checked={confirmed}
            disabled={mutation.isPending}
            onChange={(e) => setConfirmed(e.target.checked)}
          />
          <span>
            {destination
              ? <>I approve sending this tenant&apos;s data to <Text>{destination}</Text>.</>
              : "I approve sending this tenant's data to the model provider this deployment is configured with, which has not reported yet."}
          </span>
        </label>
      ) : null}
      {mutation.error ? (
        <div role="alert" className="mt-3 rounded-lg border border-red-200 bg-red-50 p-3 text-sm text-red-800">
          <Text>{mutation.error instanceof Error ? mutation.error.message : "The change failed."}</Text>
          {mutation.error instanceof DecisionEngineApiError && mutation.error.status === 409
            ? " The current state has been reloaded; close this dialog and review it before trying again."
            : null}
        </div>
      ) : null}
      <div className="ai-dialog-actions">
        <button type="button" className="ai-button" disabled={mutation.isPending} onClick={onClose}>Cancel</button>
        <button
          type="button"
          className="ai-button primary"
          disabled={mutation.isPending || (enable && !confirmed) || mutation.isError}
          onClick={() => mutation.mutate()}
        >
          {mutation.isPending ? "Saving…" : enable ? "Enable AI Assist" : "Disable AI Assist"}
        </button>
      </div>
    </Modal>
  );
}

/** Opt-in state, provider, audit history and the administrator control. */
export function ModelCallSettings() {
  const { capabilities } = useContext(AssistContext);
  const canChange = capabilities.includes(MODEL_CALLS_CAPABILITY);
  const settings = useModelCallSettings();
  const events = useRead<{ events: AssistSettingEvent[] }>("settings/events", new URLSearchParams({ limit: "5" }));
  const [open, setOpen] = useState(false);
  const s = settings.data;
  const history = events.data?.events ?? [];
  const latest = history[0];
  return (
    <section className="ai-frame mt-[18px]" aria-label="Model calls for this tenant" id="ai-assist-model-calls">
      <header className="ai-panel-head">
        <div>
          <h2>Model calls for this tenant</h2>
          <p className="mt-1 text-xs text-slate-500">
            AI Assist is opt-in: this tenant&apos;s data is sent to a model provider only after an administrator enables it.
          </p>
        </div>
        {s ? <Badge value={s.model_calls_enabled ? "enabled" : "disabled"} /> : null}
      </header>
      <div className="ai-panel-body">
        {settings.isPending ? (
          <Loading />
        ) : settings.error ? (
          <ErrorState error={settings.error} retry={() => void settings.refetch()} />
        ) : s ? (
          <>
            {s.model_calls_enabled ? (
              <div className="ai-note blue" data-testid="model-calls-state">
                <ShieldCheck className="size-4 shrink-0" />
                <span>
                  AI Assist is on. Scheduled reviews, manual reviews and setup suggestions may send this tenant&apos;s data to{" "}
                  {s.deployment ? <Text>{deploymentLabel(s.deployment)}</Text> : "the configured model provider"}.
                </span>
              </div>
            ) : (
              <div className="ai-note amber" role="status" data-testid="model-calls-state">
                <ShieldAlert className="size-4 shrink-0" />
                <span>
                  AI Assist is off for this tenant{s.explicit ? "" : " (it has never been enabled)"}. No data from this tenant
                  is sent to a model provider: manual reviews and setup suggestions are unavailable and scheduled reviews do not
                  call a model.
                </span>
              </div>
            )}
            <p className="ai-copy mt-3" data-testid="model-calls-provider">
              {s.deployment
                ? <>Model provider reported by the AI Assist worker: <strong><Text>{deploymentLabel(s.deployment)}</Text></strong> ({date(s.deployment.reported_at)}).</>
                : "No AI Assist worker has reported its model provider yet."}
            </p>
            <p className="ai-copy" data-testid="model-calls-latest">
              {latest ? (
                <>
                  {eventLabel(latest)} by <EventActor event={latest} /> {date(latest.occurred_at)}.
                </>
              ) : s.updated_at ? (
                <>Last changed {date(s.updated_at)} by <Actor id={s.updated_by ?? undefined} name={s.updated_by_name ?? undefined} />.</>
              ) : (
                "Nobody has enabled or disabled AI Assist for this tenant yet."
              )}
            </p>
            {s.reason ? <p className="ai-cell-sub">Reason: <Text>{s.reason}</Text></p> : null}
            {events.error ? (
              <p className="ai-cell-sub">The change history could not be loaded.</p>
            ) : history.length ? (
              <details className="mt-2">
                <summary className="cursor-pointer text-sm">Recent changes ({history.length})</summary>
                <ul className="mt-2 space-y-1 text-sm" aria-label="AI Assist change history">
                  {history.map((event) => (
                    <li key={event.id}>
                      <Badge value={event.model_calls_enabled ? "enabled" : "disabled"} /> {date(event.occurred_at)} by{" "}
                      <EventActor event={event} />
                      {event.reason ? <> — <Text>{event.reason}</Text></> : null}
                    </li>
                  ))}
                </ul>
              </details>
            ) : null}
            {canChange ? (
              <button type="button" className={`ai-button mt-3${s.model_calls_enabled ? "" : " primary"}`} onClick={() => setOpen(true)}>
                {s.model_calls_enabled ? "Disable AI Assist for this tenant…" : "Enable AI Assist for this tenant…"}
              </button>
            ) : (
              <p className="ai-cell-sub mt-2">
                Only an administrator with the {MODEL_CALLS_CAPABILITY} permission can enable or disable AI Assist for this tenant.
              </p>
            )}
            {open && canChange ? <EnableDialog settings={s} onClose={() => setOpen(false)} /> : null}
          </>
        ) : null}
      </div>
    </section>
  );
}
