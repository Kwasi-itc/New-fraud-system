ALTER TABLE core.adaptation_run_requests
 ADD COLUMN window_start timestamptz,
 ADD COLUMN window_end timestamptz,
 ADD CONSTRAINT adaptation_request_window_check CHECK (
  (window_start IS NULL AND window_end IS NULL) OR
  (window_start IS NOT NULL AND window_end IS NOT NULL
   AND window_end > window_start AND window_end <= window_start + interval '24 hours'
   AND window_start = date_trunc('hour',window_start,'UTC')
   AND window_end = date_trunc('hour',window_end,'UTC'))
 );
