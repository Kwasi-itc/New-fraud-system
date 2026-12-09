BEGIN;
SET LOCAL lock_timeout = '5s';
-- Stop emitting. Retain training_state_events and its sequence: undelivered
-- events must not be forgotten by an application rollback, and re-applying the
-- up migration resumes from the retained sequence.
DROP TRIGGER IF EXISTS emit_training_state_lifecycle ON case_manager.cases;
DROP TRIGGER IF EXISTS emit_training_state_transfer ON case_manager.case_decisions;
DROP TRIGGER IF EXISTS emit_training_state_link ON case_manager.case_decisions;
DROP FUNCTION IF EXISTS case_manager.emit_training_state_lifecycle();
DROP FUNCTION IF EXISTS case_manager.emit_training_state_link();
COMMIT;
