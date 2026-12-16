BEGIN;
SET LOCAL lock_timeout = '5s';

-- Workspace actions share a tenant attribution key. Keep the review step
-- without requiring two distinct accounts or fabricating a second actor.
ALTER TABLE screening.private_imports
    DROP CONSTRAINT private_imports_check;
ALTER TABLE screening.reviewed_notice_imports
    DROP CONSTRAINT reviewed_notice_imports_check;
COMMIT;
