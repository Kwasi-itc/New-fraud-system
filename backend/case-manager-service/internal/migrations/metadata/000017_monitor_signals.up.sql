BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
-- Monitor-signal intake (INTAKE_CONTRACT.md, "Monitor signals"). The decision
-- engine owns monitors and their signals (core.monitor_signals); it delivers
-- opened/updated/resolved events through POST /internal/v1/monitor-signals.
-- Case-manager owns which case a monitor's group is routed to and the copy of
-- each signal's evidence shown on the case.

-- Monitor cases are decision-less cases.
ALTER TABLE case_manager.cases DROP CONSTRAINT cases_type_check;
ALTER TABLE case_manager.cases ADD CONSTRAINT cases_type_check
 CHECK (type IN ('decision', 'continuous_screening', 'manual_screening', 'monitor'));

-- One routed case per (monitor, group): opened/updated events attach to it
-- while it is not closed; otherwise a new case is created and the route moves.
CREATE TABLE IF NOT EXISTS case_manager.monitor_case_routes (
 tenant_id uuid NOT NULL,
 monitor_id uuid NOT NULL,
 group_key text NOT NULL,
 case_id uuid NOT NULL,
 updated_at timestamptz NOT NULL,
 PRIMARY KEY (tenant_id, monitor_id, group_key),
 CONSTRAINT monitor_case_routes_group_key_length CHECK (octet_length(group_key) <= 1024),
 CONSTRAINT monitor_case_routes_case_fk FOREIGN KEY (tenant_id, case_id) REFERENCES case_manager.cases(tenant_id, id)
);
CREATE INDEX IF NOT EXISTS monitor_case_routes_case_idx ON case_manager.monitor_case_routes(tenant_id, case_id);

-- The signals attached to a case and their latest delivered state. A signal
-- normally belongs to one case; it is attached to a second case only when its
-- first case was closed while the signal stayed open.
CREATE TABLE IF NOT EXISTS case_manager.case_monitor_signals (
 tenant_id uuid NOT NULL,
 case_id uuid NOT NULL,
 signal_id uuid NOT NULL,
 monitor_id uuid NOT NULL,
 monitor_name text NOT NULL,
 group_key text NOT NULL,
 group_field text NOT NULL DEFAULT '',
 severity text NOT NULL,
 state text NOT NULL,
 resolution text NOT NULL DEFAULT '',
 last_sequence integer NOT NULL,
 last_event text NOT NULL,
 summary text NOT NULL DEFAULT '',
 evidence jsonb NOT NULL,
 first_window_start timestamptz NULL,
 last_window_end timestamptz NULL,
 windows_breached integer NOT NULL DEFAULT 0,
 opened_at timestamptz NOT NULL,
 resolved_at timestamptz NULL,
 created_at timestamptz NOT NULL,
 updated_at timestamptz NOT NULL,
 PRIMARY KEY (tenant_id, case_id, signal_id),
 CONSTRAINT case_monitor_signals_state_check CHECK (state IN ('open', 'resolved')),
 CONSTRAINT case_monitor_signals_event_check CHECK (last_event IN ('opened', 'updated', 'resolved')),
 CONSTRAINT case_monitor_signals_evidence_size CHECK (octet_length(evidence::text) <= 65536),
 CONSTRAINT case_monitor_signals_case_fk FOREIGN KEY (tenant_id, case_id) REFERENCES case_manager.cases(tenant_id, id)
);
CREATE INDEX IF NOT EXISTS case_monitor_signals_signal_idx ON case_manager.case_monitor_signals(tenant_id, signal_id, created_at DESC);

-- Receipts of monitor deliveries (idempotency by delivery id with a payload
-- hash). case_id is null when a resolved event found no case.
CREATE TABLE IF NOT EXISTS case_manager.monitor_signal_receipts (
 tenant_id uuid NOT NULL,
 delivery_id uuid NOT NULL,
 signal_id uuid NOT NULL,
 sequence integer NOT NULL,
 event text NOT NULL,
 payload_hash text NOT NULL,
 case_id uuid NULL,
 created boolean NOT NULL,
 received_at timestamptz NOT NULL,
 PRIMARY KEY (tenant_id, delivery_id),
 CONSTRAINT monitor_signal_receipts_case_fk FOREIGN KEY (tenant_id, case_id) REFERENCES case_manager.cases(tenant_id, id)
);
CREATE INDEX IF NOT EXISTS monitor_signal_receipts_received_idx ON case_manager.monitor_signal_receipts(received_at);
COMMIT;
