-- Per-task run budget caps (see agent/budget.go for the ledger itself).
--
-- The run budget (tokens and turns) could only be configured per instance
-- through ARTEX_TASK_BUDGET_{TOKENS,TURNS}: every task of a process shared the
-- same ceiling. A caller that owns the task — the Aegis dispatcher opening a
-- bounded verification run — needs to cap *this* task without touching the
-- instance.
--
-- budget_tokens / budget_turns: 0 = inherit the instance setting. A non-zero
-- value can only tighten the instance cap, never raise it: the effective cap is
-- min(instance, task) per dimension, so an operator's ceiling stays a ceiling.
-- Counting is the llm_usage ledger (one turn per metered call, tokens =
-- input + output), and an exhausted cap settles the task through the existing
-- forced wrap-up with tasks.end_reason = 'budget'.
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS budget_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS budget_turns BIGINT NOT NULL DEFAULT 0;
