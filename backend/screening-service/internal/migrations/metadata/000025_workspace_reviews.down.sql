BEGIN;
SET LOCAL lock_timeout = '5s';

-- Fail atomically if reviews made without distinct accounts exist.
ALTER TABLE screening.private_imports
    ADD CONSTRAINT private_imports_check CHECK (reviewed_by IS NULL OR reviewed_by <> created_by);
ALTER TABLE screening.reviewed_notice_imports
    ADD CONSTRAINT reviewed_notice_imports_check CHECK (reviewed_by IS NULL OR reviewed_by <> created_by);
COMMIT;
