-- Manual evidence ranges use minute precision; scheduled checkpoints remain hourly.
ALTER TABLE core.adaptation_run_requests
 DROP CONSTRAINT adaptation_request_window_check,
 ADD CONSTRAINT adaptation_request_window_check CHECK (
  (window_start IS NULL AND window_end IS NULL) OR
  (window_start IS NOT NULL AND window_end IS NOT NULL
   AND window_end >= window_start + interval '1 minute'
   AND window_end <= window_start + interval '24 hours'
   AND window_start = date_trunc('minute',window_start,'UTC')
   AND window_end = date_trunc('minute',window_end,'UTC'))
 );
