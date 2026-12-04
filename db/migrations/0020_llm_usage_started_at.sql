-- llm_usage recorded only when the call finished (`ts`) plus its duration
-- (`latency_ms`), so when a request started could only be recovered as
-- `ts - latency_ms`. Measuring the spacing between two calls on `ts` alone makes
-- a correct schedule look broken: two calls that started exactly one interval
-- apart report whatever gap their *durations* leave behind, which is below the
-- interval whenever the earlier call was slower. Recording the start makes the
-- spacing readable from the ledger itself.
--
-- Existing rows are backfilled from the two columns that already describe it, so
-- old and new traffic can be measured the same way.
--
-- The column stays nullable: an archive written before it existed restores with
-- NULL here (json_populate_recordset bypasses the SQL default), and readers
-- coalesce to ts - latency_ms.
ALTER TABLE llm_usage ADD COLUMN IF NOT EXISTS started_at TIMESTAMPTZ;

UPDATE llm_usage
   SET started_at = ts - make_interval(secs => COALESCE(latency_ms, 0) / 1000.0)
 WHERE started_at IS NULL;

ALTER TABLE llm_usage ALTER COLUMN started_at SET DEFAULT now();

CREATE INDEX IF NOT EXISTS idx_llm_usage_started_at ON llm_usage(task_id, started_at);
