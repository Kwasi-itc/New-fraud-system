-- A physical replica inherits this value. Reject unrelated databases even
-- when their names and WAL positions happen to match.
CREATE TABLE core.reporting_origin (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    origin uuid NOT NULL DEFAULT gen_random_uuid()
);
INSERT INTO core.reporting_origin DEFAULT VALUES;
